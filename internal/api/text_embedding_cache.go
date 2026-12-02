package api

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	embed "era/booru/internal/embeddings"
	"era/booru/internal/processing"
)

type textEmbeddingCacheKey struct {
	profile string
	query   string
}

type flightCall[V any] struct {
	done chan struct{}
	val  V
	err  error
}

// flightGroup deduplicates concurrent calls for the same key.
type flightGroup[K comparable, V any] struct {
	mu    sync.Mutex
	calls map[K]*flightCall[V]
}

func (g *flightGroup[K, V]) do(ctx context.Context, key K, fn func(context.Context) (V, error)) (V, error) {
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err
	}
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[K]*flightCall[V])
	}
	if call, ok := g.calls[key]; ok {
		g.mu.Unlock()
		select {
		case <-call.done:
			return call.val, call.err
		case <-ctx.Done():
			var zero V
			return zero, ctx.Err()
		}
	}
	call := &flightCall[V]{done: make(chan struct{})}
	g.calls[key] = call
	g.mu.Unlock()

	callCtx := context.WithoutCancel(ctx)
	go func() {
		defer func() {
			g.mu.Lock()
			delete(g.calls, key)
			g.mu.Unlock()
			close(call.done)
		}()
		call.val, call.err = fn(callCtx)
	}()

	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		var zero V
		return zero, ctx.Err()
	}
}

type textEmbeddingCache struct {
	lru     *lruCache[textEmbeddingCacheKey, []float32]
	flight  flightGroup[textEmbeddingCacheKey, []float32]
	ready   func() bool
	profile func() string
	embed   func(string) ([]float32, error)
}

func newTextEmbeddingCache(capacity int, profile func() string, embedFn func(string) ([]float32, error)) *textEmbeddingCache {
	return &textEmbeddingCache{
		lru:     newLRUCache[textEmbeddingCacheKey, []float32](capacity),
		profile: profile,
		embed:   embedFn,
	}
}

func newEngineTextEmbeddingCache(capacity int, engine *embed.Engine) *textEmbeddingCache {
	if engine == nil {
		return newTextEmbeddingCache(capacity, func() string { return "" }, func(string) ([]float32, error) {
			return nil, embed.ErrInitializing
		})
	}
	c := newTextEmbeddingCache(capacity, func() string { return engine.ActiveProfile().ID }, engine.TextEmbedding)
	c.ready = engine.Ready
	return c
}

func (c *textEmbeddingCache) get(key textEmbeddingCacheKey) ([]float32, bool) {
	return c.lru.get(key)
}

func (c *textEmbeddingCache) put(key textEmbeddingCacheKey, vector []float32) {
	if len(vector) == 0 {
		return
	}
	c.lru.put(key, append([]float32(nil), vector...))
}

func (c *textEmbeddingCache) resolve(ctx context.Context, limiter *processing.InferenceLimiter, text string) ([]float32, error) {
	if c == nil {
		return nil, embed.ErrInitializing
	}
	if c.ready != nil && !c.ready() {
		return nil, embed.ErrInitializing
	}
	trimmed := strings.TrimSpace(text)
	key := textEmbeddingCacheKey{profile: c.profile(), query: trimmed}
	if vec, ok := c.get(key); ok {
		return vec, nil
	}
	return c.flight.do(ctx, key, func(callCtx context.Context) ([]float32, error) {
		if vec, ok := c.get(key); ok {
			return vec, nil
		}
		var waited time.Duration
		if limiter != nil {
			started := time.Now()
			release, err := limiter.Acquire(callCtx, processing.InteractiveInference)
			if err != nil {
				return nil, err
			}
			defer release()
			waited = time.Since(started)
		}
		started := time.Now()
		vector, err := c.embed(trimmed)
		log.Printf("benchmark stage=text_search wait_ms=%.2f inference_ms=%.2f error=%t", float64(waited)/float64(time.Millisecond), float64(time.Since(started))/float64(time.Millisecond), err != nil)
		if err == nil && len(vector) > 0 {
			c.put(key, vector)
		}
		return vector, err
	})
}
