package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"

	"era/booru/internal/config"
	"era/booru/internal/db"
	"era/booru/internal/storage"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	mediaBatchLimit      = 100
	defaultJSONBodyLimit = 1 << 20
)

func validMediaIDs(ids []string) bool {
	if len(ids) == 0 || len(ids) > mediaBatchLimit {
		return false
	}
	for i, id := range ids {
		id = strings.ToLower(id)
		if !storage.ValidMediaID(id) {
			return false
		}
		ids[i] = id
	}
	return true
}

// idParam extracts the :id parameter and validates it or aborts the request with a 400 Bad Request status.
func idParam(c *gin.Context) (string, bool) {
	id := strings.ToLower(c.Param("id"))
	if !storage.ValidMediaID(id) {
		c.AbortWithStatus(http.StatusBadRequest)
		return "", false
	}
	return id, true
}

// bindJSONOrAbort binds a bounded JSON body into dst or aborts with 400/413 status.
func bindJSONOrAbort(c *gin.Context, dst any) bool {
	return bindLimitedJSONOrAbort(c, dst, defaultJSONBodyLimit)
}

func bindLimitedJSONOrAbort(c *gin.Context, dst any, maxBytes int64) bool {
	if c.Request == nil || c.Request.Body == nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return false
	}
	body := c.Request.Body
	if maxBytes > 0 {
		body = http.MaxBytesReader(c.Writer, body, maxBytes)
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		var limitErr *http.MaxBytesError
		if errors.As(err, &limitErr) {
			c.AbortWithStatus(http.StatusRequestEntityTooLarge)
		} else {
			c.AbortWithStatus(http.StatusBadRequest)
		}
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return false
	}
	return true
}

// bindIDAndJSON extracts an ID and binds the JSON body.
func bindIDAndJSON[T any](c *gin.Context, dst *T) (string, bool) {
	id, ok := idParam(c)
	if !ok {
		return "", false
	}
	if !bindJSONOrAbort(c, dst) {
		return "", false
	}
	return id, true
}

// normalizeTags trims, deduplicates and returns clean tag values.
func normalizeTags(tags []string) []string {
	seen := map[string]struct{}{}
	clean := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			clean = append(clean, t)
		}
	}
	return clean
}

// abortInternalError logs err with context and aborts the Gin request with 500.
func abortInternalError(c *gin.Context, action string, err error) {
	log.Printf("%s: %v", action, err)
	c.AbortWithStatus(http.StatusInternalServerError)
}

func isRequestTooLarge(err error) bool {
	var limitErr *http.MaxBytesError
	return errors.As(err, &limitErr)
}

func applyMaxBodyBytes(c *gin.Context, maxBytes int64) bool {
	if maxBytes <= 0 {
		maxBytes = config.DefaultMaxUploadBytes
	}
	if c.Request != nil && c.Request.ContentLength > maxBytes {
		c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body exceeds upload limit"})
		return false
	}
	if c.Request != nil && c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	}
	return true
}

// HiddenFilterCache caches the active hidden tag filter expression across requests.
type HiddenFilterCache struct {
	mu       sync.RWMutex
	loaded   bool
	value    string
	revision uint64
}

// NewHiddenFilterCache constructs an empty HiddenFilterCache.
func NewHiddenFilterCache() *HiddenFilterCache {
	return &HiddenFilterCache{}
}

func (c *HiddenFilterCache) get(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	if c == nil {
		return db.ActiveHiddenTagFilterValue(ctx, pool)
	}
	c.mu.RLock()
	if c.loaded {
		val := c.value
		c.mu.RUnlock()
		return val, nil
	}
	revision := c.revision
	c.mu.RUnlock()

	val, err := db.ActiveHiddenTagFilterValue(ctx, pool)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	if c.loaded {
		val = c.value
	} else if c.revision == revision {
		c.value = val
		c.loaded = true
	}
	c.mu.Unlock()
	return val, nil
}

func (c *HiddenFilterCache) invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.revision++
	c.loaded = false
	c.value = ""
	c.mu.Unlock()
}
