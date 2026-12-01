package api

import (
	"context"
	"log"
	"strings"
	"time"

	embed "era/booru/internal/embeddings"
	"era/booru/internal/processing"
)

type textEmbeddingCacheKey struct {
	profile string
	query   string
}

type textEmbeddingCache struct {
	lru     *lruCache[textEmbeddingCacheKey, []float32]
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
	if !embed.Ready() {
		return nil, embed.ErrInitializing
	}
	trimmed := strings.TrimSpace(text)
	key := textEmbeddingCacheKey{profile: c.profile(), query: trimmed}
	if vec, ok := c.get(key); ok {
		return vec, nil
	}
	var waited time.Duration
	if limiter != nil {
		started := time.Now()
		release, err := limiter.Acquire(ctx, processing.InteractiveInference)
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
}
