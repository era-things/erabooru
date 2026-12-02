package api

import (
	"errors"
	"fmt"
	"net/http"
	"os"

	"era/booru/internal/storage"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var originalContentTypes = map[string]string{
	"jpeg": "image/jpeg", "jpg": "image/jpeg",
	"png": "image/png", "gif": "image/gif", "webp": "image/webp",
	"avif": "image/avif", "heif": "image/heif", "heic": "image/heic", "hif": "image/heif",
	"tiff": "image/tiff", "tif": "image/tiff", "bmp": "image/bmp",
	"mp4": "video/mp4", "webm": "video/webm", "mov": "video/quicktime",
	"mkv": "video/x-matroska", "avi": "video/x-msvideo",
}

type cachedMediaFile struct {
	format     string
	generation string
}

func serveMediaFile(pool *pgxpool.Pool, store *storage.Store, fileCache *lruCache[string, cachedMediaFile], preview, devMode bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		requestedGeneration := c.Query("g")
		if requestedGeneration == "" {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		var format, generation, status string
		if !devMode && fileCache != nil {
			if cached, hit := fileCache.get(id); hit && cached.generation == requestedGeneration {
				format, generation, status = cached.format, cached.generation, "ready"
			}
		}
		if status == "" {
			err := pool.QueryRow(c.Request.Context(), `SELECT COALESCE(format, ''), generation, status FROM media WHERE id=$1`, id).
				Scan(&format, &generation, &status)
			if errors.Is(err, pgx.ErrNoRows) {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
			if err != nil {
				abortInternalError(c, "look up file "+id, err)
				return
			}
			if generation != requestedGeneration {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
			if !devMode && fileCache != nil && status == "ready" {
				fileCache.put(id, cachedMediaFile{format: format, generation: generation})
			}
		}
		path, contentType := store.OriginalPath(id), originalContentTypes[format]
		if preview {
			path, contentType = store.PreviewPath(id), "image/jpeg"
		}
		file, err := os.Open(path)
		if os.IsNotExist(err) {
			if fileCache != nil {
				fileCache.delete(id)
			}
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if err != nil {
			abortInternalError(c, "open file "+id, err)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			abortInternalError(c, "stat file "+id, err)
			return
		}
		if !info.Mode().IsRegular() {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if contentType == "" {
			contentType = "application/octet-stream"
			c.Header("Content-Disposition", "attachment")
		}
		c.Header("Content-Type", contentType)
		c.Header("X-Content-Type-Options", "nosniff")
		cacheControl := "no-cache"
		if devMode {
			cacheControl = "no-store"
		} else if status == "ready" {
			// Both originals and ready previews are immutable for a given generation.
			cacheControl = "private, max-age=31536000, immutable"
		}
		c.Header("Cache-Control", cacheControl)
		etag := fmt.Sprintf(`"%s-%s-%s"`, id, generation, format)
		if preview {
			etag = fmt.Sprintf(`W/"%s-%s-%x-%x"`, id, generation, info.ModTime().UnixNano(), info.Size())
		}
		c.Header("ETag", etag)
		http.ServeContent(c.Writer, c.Request, "", info.ModTime(), file)
	}
}
