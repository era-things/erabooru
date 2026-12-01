package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"era/booru/internal/db"
	embed "era/booru/internal/embeddings"
	"era/booru/internal/processing"
	"era/booru/internal/queue"
	"era/booru/internal/search"
	"era/booru/internal/storage"
	"era/booru/internal/workers/tagworker"
	pgvector "github.com/pgvector/pgvector-go"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

func RegisterMediaRoutes(r *gin.Engine, pool *pgxpool.Pool, store *storage.Store, queueClient *river.Client[pgx.Tx], limiter *processing.InferenceLimiter, notifier tagworker.Notifier, devMode bool) {
	textCache := newTextEmbeddingCache(256, func() string { return embed.ActiveProfile().ID }, embed.TextEmbedding)
	r.GET("/api/media/previews", listPreviewsHandler(pool, limiter, textCache))
	r.GET("/api/media/ingestion", mediaIngestionHandler(pool))
	r.GET("/api/media/:id", getMediaHandler(pool))
	r.HEAD("/api/media/:id", headMediaHandler(pool))
	r.GET("/api/media/:id/similar", similarMediaByIDHandler(pool))
	r.POST("/api/media", uploadMediaHandlerWith(pool, store, queueClient, notifier))
	r.POST("/api/media/import", func(c *gin.Context) {
		importMediaHandlerWith(pool, store, queueClient, embed.ActiveProfile(), notifier)(c)
	})
	r.GET("/api/embeddings/profile", func(c *gin.Context) { embeddingProfileHandler(embed.ActiveProfile())(c) })
	r.POST("/api/media/:id/tags", updateMediaTagsHandler(pool, notifier))
	r.POST("/api/media/:id/dates", updateMediaDatesHandler(pool))
	r.DELETE("/api/media/:id", deleteMediaHandler(pool, queueClient, notifier))
	originals := serveMediaFile(pool, store, false, devMode)
	previews := serveMediaFile(pool, store, true, devMode)
	r.GET("/files/originals/:id", originals)
	r.HEAD("/files/originals/:id", originals)
	r.GET("/files/previews/:id", previews)
	r.HEAD("/files/previews/:id", previews)
}

func mediaSearchQueries(params url.Values) (tags, vector string, random bool) {
	tags = strings.TrimSpace(params.Get("q"))
	if params.Get("sort") == "random" {
		return tags, "", true
	}
	return tags, strings.TrimSpace(params.Get("vector_q")), false
}

func listPreviewsHandler(pool *pgxpool.Pool, limiter *processing.InferenceLimiter, textCache *textEmbeddingCache) gin.HandlerFunc {
	return func(c *gin.Context) {
		params := c.Request.URL.Query()
		tagQuery, vectorQuery, randomSort := mediaSearchQueries(params)
		if filterExpr, err := db.ActiveHiddenTagFilterValue(c.Request.Context(), pool); err != nil {
			log.Printf("load hidden tag filter: %v", err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		} else if filterExpr != "" {
			if tagQuery != "" {
				tagQuery = strings.TrimSpace(tagQuery + " " + filterExpr)
			} else {
				tagQuery = filterExpr
			}
		}
		pageSize, err := strconv.Atoi(params.Get("page_size"))
		if err != nil || pageSize < 1 {
			pageSize = 60
		}
		if pageSize > 60 {
			pageSize = 60
		}
		cursor := strings.TrimSpace(params.Get("cursor"))

		var (
			items      []db.Media
			nextCursor string
		)

		if randomSort {
			items, nextCursor, err = search.RandomMedia(c.Request.Context(), pool, tagQuery, params.Get("seed"), pageSize, cursor)
			if err != nil {
				if errors.Is(err, search.ErrInvalidCursor) {
					c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				} else {
					log.Printf("random media search: %v", err)
					c.AbortWithStatus(http.StatusInternalServerError)
				}
				return
			}
		} else if vectorQuery != "" {
			requestCtx := c.Request.Context()
			vectorName := "vision"
			excludeID := ""
			var vec []float32

			if strings.HasPrefix(vectorQuery, "media:") {
				raw := strings.TrimSpace(strings.TrimPrefix(vectorQuery, "media:"))
				desiredName := "vision"
				if parts := strings.SplitN(raw, ":", 2); len(parts) == 2 {
					if parts[0] != "" {
						desiredName = parts[0]
					}
					raw = parts[1]
				}
				excludeID = strings.TrimSpace(raw)
				if lower := strings.ToLower(excludeID); storage.ValidMediaID(lower) {
					excludeID = lower
				}
				if desiredName != "" {
					vectorName = desiredName
				}
				if excludeID != "" {
					loaded, actualName, loadErr := db.GetMediaVector(requestCtx, pool, excludeID, desiredName)
					if loadErr != nil {
						log.Printf("load media vector %s: %v", excludeID, loadErr)
						c.AbortWithStatus(http.StatusInternalServerError)
						return
					}
					if actualName != "" {
						vectorName = actualName
					}
					vec = loaded
				}
			} else {
				var embedErr error
				vec, embedErr = textCache.resolve(requestCtx, limiter, vectorQuery)
				if embedErr != nil {
					log.Printf("text embedding %q failed: %v", vectorQuery, embedErr)
					c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": embedErr.Error()})
					return
				}
			}

			if len(vec) == 0 {
				items = []db.Media{}
			} else {
				items, nextCursor, err = search.SimilarMediaByVector(requestCtx, pool, vectorName, vec, pageSize, cursor, excludeID, tagQuery)
				if err != nil {
					log.Printf("vector media search: %v", err)
					c.AbortWithStatus(http.StatusInternalServerError)
					return
				}
			}
		} else {
			items, nextCursor, err = search.SearchMedia(c.Request.Context(), pool, tagQuery, pageSize, cursor)
			if err != nil {
				log.Printf("search media: %v", err)
				c.AbortWithStatus(http.StatusInternalServerError)
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"media": mediaResponses(items, true), "next_cursor": nextCursor})
	}
}

// Existence is independent of processing state and hidden-tag filters, just as
// duplicate detection during upload is. Deleted records are absent from media.
func headMediaHandler(pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		id, ok := idParam(c)
		if !ok {
			return
		}
		exists, err := db.MediaExists(c.Request.Context(), pool, strings.ToLower(id))
		if err != nil {
			log.Printf("check media %s: %v", id, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		if !exists {
			c.Status(http.StatusNotFound)
			return
		}
		c.Status(http.StatusOK)
	}
}

func getMediaHandler(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			log.Printf("invalid media ID: %s", c.Param("id"))
			return
		}

		item, err := db.GetMediaDetail(c.Request.Context(), pool, id)
		if err != nil {
			log.Printf("get media %s: %v", id, err)
			if errors.Is(err, pgx.ErrNoRows) {
				c.AbortWithStatus(http.StatusNotFound)
			} else {
				c.AbortWithStatus(http.StatusInternalServerError)
			}
			return
		}

		url := mediaURL(id, item.Generation, false)
		dates := make([]gin.H, 0, len(item.Dates))
		for _, date := range item.Dates {
			dates = append(dates, gin.H{"name": date.Name, "value": date.Value})
		}
		embeddings := make([]gin.H, 0, len(item.Embeddings))
		for _, embedding := range item.Embeddings {
			embeddings = append(embeddings, gin.H{"space": embedding.Space, "status": embedding.Status, "error": embedding.Error})
		}

		c.JSON(http.StatusOK, gin.H{
			"status":                 item.Status,
			"error":                  item.Error,
			"embedding_availability": embeddingAvailability(item),
			"id":                     item.ID,
			"original_name":          item.OriginalName,
			"url":                    url,
			"width":                  item.Width,
			"height":                 item.Height,
			"format":                 item.Format,
			"duration":               item.Duration,
			"size":                   item.Size,
			"tags":                   makeTagSummaries(item.Tags),
			"dates":                  dates,
			"embeddings":             embeddings,
		})
	}
}

func similarMediaByIDHandler(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		cursor := c.Query("cursor")
		approximate := c.Query("approximate") == "true"
		if approximate && cursor != "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "approximate searches return a single page"})
			return
		}
		space := strings.TrimSpace(c.DefaultQuery("space", db.DefaultEmbeddingSpace))
		limit, err := strconv.Atoi(c.DefaultQuery("limit", "5"))
		if err != nil || limit < 1 {
			limit = 5
		}
		if limit > 50 {
			limit = 50
		}
		vector, _, err := db.GetMediaVector(c.Request.Context(), pool, id, space)
		if err != nil {
			log.Printf("load media embedding %s/%s: %v", id, space, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		if len(vector) == 0 {
			c.JSON(http.StatusOK, gin.H{"media": []gin.H{}})
			return
		}

		filterExpr, filterErr := db.ActiveHiddenTagFilterValue(c.Request.Context(), pool)
		if filterErr != nil {
			log.Printf("load hidden tag filter: %v", filterErr)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		filterExpr = strings.TrimSpace(filterExpr)

		var results []db.Media
		var nextCursor string
		if approximate {
			results, err = search.ApproximateSimilarMediaByVector(c.Request.Context(), pool, space, vector, limit, id, filterExpr)
		} else {
			results, nextCursor, err = search.SimilarMediaByVector(c.Request.Context(), pool, space, vector, limit, cursor, id, filterExpr)
		}
		if errors.Is(err, search.ErrInvalidCursor) {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid cursor"})
			return
		}
		if err != nil {
			log.Printf("similar media search: %v", err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}

		c.JSON(http.StatusOK, gin.H{"media": mediaResponses(results, true), "next_cursor": nextCursor})
	}
}

func uploadMediaHandler(pool *pgxpool.Pool, store *storage.Store, queueClient *river.Client[pgx.Tx]) gin.HandlerFunc {
	return uploadMediaHandlerWith(pool, store, queueClient, nil)
}

func uploadMediaHandlerWith(pool *pgxpool.Pool, store *storage.Store, queueClient *river.Client[pgx.Tx], notifier tagworker.Notifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		reader, err := c.Request.MultipartReader()
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "expected multipart/form-data"})
			return
		}
		file, err := reader.NextPart()
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "missing file part"})
			return
		}
		contentType, originalName, err := readMediaFile(file)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		staged, err := store.StageOriginal(c.Request.Context(), file)
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		defer staged.Close()
		if _, err := reader.NextPart(); err != io.EOF {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "expected exactly one file part"})
			return
		}
		completeMediaUpload(c, pool, store, queueClient, notifier, staged, contentType, originalName, nil, "")
	}
}

// File installation and rollback cleanup share the per-ID transaction lock with
// deletion and repair. Streaming and multipart validation happen before locking.
func completeMediaUpload(c *gin.Context, pool *pgxpool.Pool, store *storage.Store, queueClient *river.Client[pgx.Tx], notifier tagworker.Notifier, staged *storage.StagedOriginal, contentType, originalName string, vector []float32, profile string) {
	ctx := c.Request.Context()
	id := staged.ID
	tx, err := pool.Begin(ctx)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := db.LockMediaTx(ctx, tx, id); err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	fileExisted, err := staged.Install()
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	committed := false
	commitAttempted := false
	defer func() {
		if !committed && !commitAttempted && !fileExisted {
			_ = store.Remove(id)
		}
	}()
	generation, err := db.NewMediaGeneration()
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	// An explicit upload starts a new generation after a prior deletion.
	if _, err := tx.Exec(ctx, `DELETE FROM deleted_media WHERE id=$1`, id); err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	created, err := db.InsertQueuedMedia(ctx, tx, id, generation, originalName, staged.Size, time.Now().UTC())
	if err == nil && created && vector != nil {
		err = db.ImportEmbeddingTx(ctx, tx, id, generation, pgvector.NewVector(vector), profile)
	}
	if err == nil && created {
		err = queue.EnqueueTx(ctx, queueClient, tx, queue.ProcessArgs{Key: id, Generation: generation, ContentType: contentType})
	}
	if err == nil {
		commitAttempted = true
		err = tx.Commit(ctx)
	}
	if err != nil {
		log.Printf("enqueue process %s: %v", id, err)
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	committed = true
	if created && vector != nil && notifier != nil {
		notifier.NotifySync()
		notifier.NotifyPool()
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	c.JSON(status, gin.H{"id": id, "existed": !created})
}

func embeddingAvailability(item db.Media) string {
	for _, embedding := range item.Embeddings {
		if embedding.Status == "ready" {
			return "available"
		}
	}
	if !embed.Available() {
		return "unavailable"
	}
	if len(item.Embeddings) > 0 {
		return "available"
	}
	if item.Status == "queued" || item.Status == "processing" || item.Status == "retrying" {
		return "pending"
	}
	return "missing" // Settled media with no job; repair can schedule it.
}

func updateMediaTagsHandler(pool *pgxpool.Pool, notifier tagworker.Notifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		var body struct {
			Tags []string `json:"tags"`
		}
		id, ok := bindIDAndJSON(c, &body)
		if !ok {
			return
		}

		clean := normalizeTags(body.Tags)

		if err := db.SetMediaTags(c.Request.Context(), pool, id, clean); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
			log.Printf("update media tags %s: %v", id, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		if notifier != nil {
			notifier.NotifySync()
		}
		c.Status(http.StatusOK)
	}
}

func updateMediaDatesHandler(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var body struct {
			Dates []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"dates"`
		}
		id, ok := bindIDAndJSON(c, &body)
		if !ok {
			return
		}

		vals := make([]db.DateValue, 0, len(body.Dates))
		seen := make(map[string]bool, len(body.Dates))
		for _, d := range body.Dates {
			if strings.TrimSpace(d.Name) == "" || seen[d.Name] {
				c.JSON(http.StatusBadRequest, gin.H{"error": "date names must be non-empty and unique"})
				return
			}
			seen[d.Name] = true
			t, err := time.Parse("2006-01-02", d.Value)
			if err != nil {
				log.Printf("parse date %s: %v", d.Value, err)
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
			vals = append(vals, db.DateValue{Name: d.Name, Value: t})
		}

		if err := db.SetMediaDates(c.Request.Context(), pool, id, vals); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
			log.Printf("update media dates %s: %v", id, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusOK)
	}
}

func deleteMediaHandler(pool *pgxpool.Pool, client *river.Client[pgx.Tx], notifier tagworker.Notifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := idParam(c)
		if !ok {
			return
		}
		ctx := c.Request.Context()
		tx, err := pool.Begin(ctx)
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		if err := db.LockMediaTx(ctx, tx, id); err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		generation, err := db.MarkDeletedTx(ctx, tx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			c.Status(http.StatusNoContent)
			return
		}
		if err == nil {
			err = queue.EnqueueTx(ctx, client, tx, queue.CleanupArgs{Key: id, Generation: generation})
		}
		if err == nil {
			err = tx.Commit(ctx)
		}
		if err != nil {
			log.Printf("delete media %s: %v", id, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		if notifier != nil {
			notifier.NotifySync()
			notifier.NotifyPool()
		}
		c.Status(http.StatusNoContent)
	}
}

func mediaURL(id, generation string, preview bool) string {
	base := "/files/originals/" + id
	if preview {
		base = "/files/previews/" + id
	}
	if generation != "" {
		return base + "?g=" + generation
	}
	return base
}
