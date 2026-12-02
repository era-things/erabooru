package api

import (
	"context"
	"log"
	"net/http"
	"time"

	"era/booru/internal/db"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

func MediaStatsHandler(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()
		stats, err := db.GetMediaStats(ctx, pool)
		if err != nil {
			log.Printf("read media stats: %v", err)
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"media_count":   stats.Total,
			"image_count":   stats.Images,
			"video_count":   stats.Videos,
			"size_bytes":    stats.SizeBytes,
			"last_activity": stats.LastActivity,
		})
	}
}
