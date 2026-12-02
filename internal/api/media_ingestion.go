package api

import (
	"log"
	"net/http"

	"era/booru/internal/db"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type mediaIngestionResponse struct {
	mediaResponse
	Status string `json:"status"`
}

func mediaIngestionHandler(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		ids := c.QueryArray("id")
		if !validMediaIDs(ids) {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Provide between 1 and 100 valid media IDs."})
			return
		}
		rows, err := pool.Query(c.Request.Context(), `SELECT id,generation,original_name,status,
 COALESCE(format,''),COALESCE(width,0),COALESCE(height,0)
FROM media WHERE id=ANY($1)`, ids)
		if err != nil {
			log.Printf("load media ingestion state: %v", err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (mediaIngestionResponse, error) {
			var m db.Media
			err := row.Scan(&m.ID, &m.Generation, &m.OriginalName, &m.Status, &m.Format, &m.Width, &m.Height)
			item := mediaIngestionResponse{mediaResponse: newMediaResponse(m, true), Status: m.Status}
			if m.Status != "ready" {
				item.URL = ""
			}
			return item, err
		})
		if err != nil {
			log.Printf("read media ingestion state: %v", err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"media": items})
	}
}
