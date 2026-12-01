package api

import (
	"container/list"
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

type textEmbeddingCacheEntry struct {
	key    textEmbeddingCacheKey
	vector []float32
}

type textEmbeddingCache struct {
	mu       sync.Mutex
	capacity int
	entries  map[textEmbeddingCacheKey]*list.Element
	order    *list.List
	profile  func() string
	embed    func(string) ([]float32, error)
}

func newTextEmbeddingCache(capacity int, profile func() string, embedFn func(string) ([]float32, error)) *textEmbeddingCache {
	return &textEmbeddingCache{
		capacity: capacity,
		entries:  make(map[textEmbeddingCacheKey]*list.Element),
		order:    list.New(),
		profile:  profile,
		embed:    embedFn,
	}
}

func (c *textEmbeddingCache) get(key textEmbeddingCacheKey) ([]float32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(textEmbeddingCacheEntry).vector, true
	}
	return nil, false
}

func (c *textEmbeddingCache) put(key textEmbeddingCacheKey, vector []float32) {
	if c.capacity <= 0 || len(vector) == 0 {
		return
	}
	stored := append([]float32(nil), vector...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		elem.Value = textEmbeddingCacheEntry{key: key, vector: stored}
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(textEmbeddingCacheEntry{key: key, vector: stored})
	c.entries[key] = elem
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(textEmbeddingCacheEntry).key)
	}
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
