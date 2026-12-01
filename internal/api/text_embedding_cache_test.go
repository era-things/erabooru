package api

import (
	"context"
	"errors"
	"slices"
	"testing"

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
