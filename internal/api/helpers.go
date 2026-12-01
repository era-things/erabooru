package api

import (
	"net/http"
	"strings"

	"era/booru/internal/storage"
	"github.com/gin-gonic/gin"
)

const mediaBatchLimit = 100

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

// bindJSONOrAbort binds JSON body into dst or aborts with 400 status.
func bindJSONOrAbort(c *gin.Context, dst any) bool {
	if err := c.BindJSON(dst); err != nil {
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
