package api

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	"era/booru/internal/queue"
	"era/booru/internal/workers/tagworker"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

func RegisterAdminRoutes(r *gin.Engine, pool *pgxpool.Pool, client *river.Client[pgx.Tx], notifier tagworker.Notifier, limits config.MetadataImportLimits) {
	r.POST("/api/admin/regenerate", func(c *gin.Context) {
		result, err := client.Insert(c.Request.Context(), queue.RepairMediaArgs{}, nil)
		if err != nil {
			log.Printf("enqueue repair scan: %v", err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		c.Header("Location", fmt.Sprintf("/api/admin/regenerate/%d", result.Job.ID))
		c.JSON(http.StatusAccepted, gin.H{"job_id": result.Job.ID, "state": result.Job.State})
	})
	r.GET("/api/admin/regenerate/:job", repairStatusHandler(client))
	r.GET("/api/admin/metadata", exportMetadataHandler(pool))
	r.POST("/api/admin/metadata", importMetadataHandler(pool, notifier, limits))
}

func repairStatusHandler(client *river.Client[pgx.Tx]) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		id, err := strconv.ParseInt(c.Param("job"), 10, 64)
		if err != nil || id < 1 {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		job, err := client.JobGet(c.Request.Context(), id)
		if errors.Is(err, river.ErrNotFound) || (err == nil && job.Kind != (queue.RepairMediaArgs{}).Kind()) {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("load repair job %d: %v", id, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		c.JSON(http.StatusOK, gin.H{"job_id": job.ID, "state": job.State, "result": json.RawMessage(job.Output())})
	}
}

type metadataHeader struct {
	Version   int       `json:"version"`
	CreatedAt time.Time `json:"createdAt"`
}

func exportMetadataHandler(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var gz *gzip.Writer
		var enc *json.Encoder
		start := func() error {
			c.Header("Content-Type", "application/gzip")
			c.Header("Content-Disposition", "attachment; filename=\"metadata.ndjson.gz\"")
			c.Header("Cache-Control", "no-store")
			gz = gzip.NewWriter(c.Writer)
			enc = json.NewEncoder(gz)
			return enc.Encode(metadataHeader{Version: 3, CreatedAt: time.Now().UTC()})
		}
		err := db.StreamMediaMetadata(c.Request.Context(), pool, func(media db.MediaMetadata) error {
			if enc == nil {
				if err := start(); err != nil {
					return err
				}
			}
			item := metadataRecord{ID: media.ID, OriginalName: media.OriginalName, UploadedAt: media.UploadedAt,
				Tags: media.Tags, NegativeTags: media.NegativeTags, Dates: make([]metadataDate, len(media.Dates))}
			for i, date := range media.Dates {
				item.Dates[i] = metadataDate{Name: date.Name, Value: date.Value.Format("2006-01-02")}
			}
			return enc.Encode(item)
		})
		if err != nil {
			log.Printf("stream metadata export: %v", err)
			if gz == nil {
				c.AbortWithStatus(http.StatusInternalServerError)
			}
			// A partial archive must never receive a valid gzip trailer.
			return
		}
		if gz == nil {
			if err := start(); err != nil {
				log.Printf("start metadata export: %v", err)
				return
			}
		}
		if err := gz.Close(); err != nil {
			log.Printf("finish metadata export: %v", err)
		}
	}
}

func importMetadataHandler(pool *pgxpool.Pool, notifier tagworker.Notifier, limits config.MetadataImportLimits) gin.HandlerFunc {
	limits = limits.WithDefaults()
	return func(c *gin.Context) {
		restored, status, err := importMetadata(c, pool, limits)
		if restored > 0 && notifier != nil {
			notifier.NotifySync()
		}
		if err != nil {
			log.Printf("import metadata after %d committed records: %v", restored, err)
			var limitError *http.MaxBytesError
			switch {
			case errors.As(err, &limitError):
				status, err = http.StatusRequestEntityTooLarge, errors.New("metadata archive exceeds the import limit")
			case status == http.StatusInternalServerError:
				err = errors.New("could not restore metadata")
			}
			c.JSON(status, gin.H{"error": err.Error(), "records_restored": restored})
			return
		}
		c.JSON(http.StatusOK, gin.H{"records_restored": restored})
	}
}

func importMetadata(c *gin.Context, pool *pgxpool.Pool, limits config.MetadataImportLimits) (int, int, error) {
	ctx := c.Request.Context()
	body := http.MaxBytesReader(c.Writer, c.Request.Body, limits.Compressed)
	defer body.Close()
	if c.Request.ContentLength > limits.Compressed {
		return 0, http.StatusRequestEntityTooLarge, &http.MaxBytesError{Limit: limits.Compressed}
	}
	gz, err := gzip.NewReader(body)
	if err != nil {
		return 0, http.StatusBadRequest, fmt.Errorf("read gzip header: %w", err)
	}
	defer gz.Close()

	// MaxBytesReader reports overflow separately from EOF, which means an
	// apparently complete JSON record at the limit cannot hide a bad trailer.
	dec := json.NewDecoder(http.MaxBytesReader(nil, gz, limits.Expanded))
	var header metadataHeader
	if err := dec.Decode(&header); err != nil {
		return 0, http.StatusBadRequest, fmt.Errorf("read metadata header: %w", err)
	}
	if header.Version != 3 {
		return 0, http.StatusBadRequest, errors.New("unsupported metadata version")
	}

	const chunkSize = 250
	chunk := make([]db.MediaMetadata, 0, chunkSize)
	restored := 0
	for {
		var item metadataRecord
		err := dec.Decode(&item)
		end := err == io.EOF
		if err != nil && !end {
			return restored, http.StatusBadRequest, fmt.Errorf("read metadata record: %w", err)
		}
		if !end {
			metadata, err := item.metadata()
			if err != nil {
				return restored, http.StatusBadRequest, err
			}
			chunk = append(chunk, metadata)
		}
		if end || len(chunk) == chunkSize {
			n, err := db.RestoreMediaMetadataBatch(ctx, pool, chunk)
			if err != nil {
				return restored, http.StatusInternalServerError, err
			}
			restored += n
			chunk = chunk[:0]
		}
		if end {
			return restored, http.StatusOK, nil
		}
	}
}
