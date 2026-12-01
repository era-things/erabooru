package api

import (
	"errors"
	"fmt"
	"log"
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

func serveMediaFile(pool *pgxpool.Pool, store *storage.Store, preview, devMode bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		var format, generation, status string
		err := pool.QueryRow(c.Request.Context(), `SELECT COALESCE(format, ''), generation, status FROM media WHERE id=$1`, id).
			Scan(&format, &generation, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("look up file %s: %v", id, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		path, contentType := store.OriginalPath(id), originalContentTypes[format]
		if preview {
			path, contentType = store.PreviewPath(id), "image/jpeg"
		}
		file, err := os.Open(path)
		if os.IsNotExist(err) {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("open file %s: %v", id, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			log.Printf("stat file %s: %v", id, err)
			c.AbortWithStatus(http.StatusInternalServerError)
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
		} else if !preview && status == "ready" && generation != "" && c.Query("g") == generation {
			// Originals are content-addressed; keep derived previews revalidatable until preview URLs are byte-versioned.
			cacheControl = "private, max-age=31536000, immutable"
		}
		c.Header("Cache-Control", cacheControl)
		// Originals are content-addressed. Previews can change within a generation.
		etag := fmt.Sprintf(`"%s-%s-%s"`, id, generation, format)
		if preview {
			etag = fmt.Sprintf(`W/"%s-%s-%x-%x"`, id, generation, info.ModTime().UnixNano(), info.Size())
		}
		c.Header("ETag", etag)
		http.ServeContent(c.Writer, c.Request, "", info.ModTime(), file)
	}
}
