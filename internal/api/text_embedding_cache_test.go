package api

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"era/booru/internal/processing"
)

func TestTextEmbeddingCacheHitsAndEvicts(t *testing.T) {
	profile := "profile-a"
	calls := 0
	cache := newTextEmbeddingCache(2, func() string { return profile }, func(query string) ([]float32, error) {
		calls++
		return []float32{float32(calls), float32(len(query))}, nil
	})
	limiter := processing.NewInferenceLimiter(1)
	ctx := context.Background()

	first, err := cache.resolve(ctx, limiter, "  cat  ")
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.resolve(ctx, limiter, "cat")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !slices.Equal(first, second) {
		t.Fatalf("expected cache hit for identical normalized query: calls=%d first=%v second=%v", calls, first, second)
	}

	if _, err := cache.resolve(ctx, limiter, "dog"); err != nil {
		t.Fatal(err)
	}
	// Access "cat" again so "dog" becomes least recently used and is evicted next.
	if _, err := cache.resolve(ctx, limiter, "cat"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("expected cached cat hit before eviction check, calls=%d", calls)
	}
	if _, err := cache.resolve(ctx, limiter, "bird"); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.resolve(ctx, limiter, "dog"); err != nil {
		t.Fatal(err)
	}
	if calls != 4 {
		t.Fatalf("expected evicted dog entry to recompute: calls=%d, want 4", calls)
	}

	// Switching profiles isolates cached vectors without cross-profile hits.
	profile = "profile-b"
	if _, err := cache.resolve(ctx, limiter, "cat"); err != nil {
		t.Fatal(err)
	}
	if calls != 5 {
		t.Fatalf("expected new profile to recompute: calls=%d, want 5", calls)
	}
}

func TestTextEmbeddingCacheDoesNotStoreErrors(t *testing.T) {
	fail := true
	cache := newTextEmbeddingCache(4, func() string { return "p1" }, func(string) ([]float32, error) {
		if fail {
			return nil, errors.New("temporary inference failure")
		}
		return []float32{1, 2}, nil
	})
	ctx := context.Background()
	if _, err := cache.resolve(ctx, nil, "sunset"); err == nil {
		t.Fatal("expected error on failed inference")
	}
	fail = false
	vec, err := cache.resolve(ctx, nil, "sunset")
	if err != nil || !slices.Equal(vec, []float32{1, 2}) {
		t.Fatalf("expected retry after failure to succeed, got vec=%v err=%v", vec, err)
	}
}

func TestTextEmbeddingCacheSingleflightDeduplicatesConcurrentRequests(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var closeOnce sync.Once
	cache := newTextEmbeddingCache(8, func() string { return "p1" }, func(query string) ([]float32, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return []float32{3, 4, float32(len(query))}, nil
	})
	const callers = 6
	results := make([][]float32, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results[idx], errs[idx] = cache.resolve(ctx, nil, "  ocean  ")
		}(i)
	}
	<-started
	// Give the other callers a moment to join the in-flight call.
	time.Sleep(15 * time.Millisecond)
	closeOnce.Do(func() { close(release) })
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 singleflight inference call, got %d", got)
	}
	for i := range callers {
		if errs[i] != nil || !slices.Equal(results[i], []float32{3, 4, 5}) {
			t.Fatalf("caller %d got vec=%v err=%v", i, results[i], errs[i])
		}
	}
}
