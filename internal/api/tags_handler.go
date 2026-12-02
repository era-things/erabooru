package api

import (
	"context"
	"log"
	"net/http"
	"strings"

	"era/booru/internal/db"
	embed "era/booru/internal/embeddings"
	"era/booru/internal/search"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type tagSummary struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func RegisterTagRoutes(r *gin.Engine, pool *pgxpool.Pool, engine *embed.Engine, vectorStore *search.VectorStore) {
	r.GET("/api/tags", listTagsHandler(pool))
	r.GET("/api/tags/suggest", suggestTagsHandler(pool))
	r.GET("/api/tags/review", tagReviewHandler(pool, vectorStore, func() []string {
		if engine == nil {
			return nil
		}
		return engine.ActiveProfile().CompatibleIDs()
	}))
}

func tagReviewHandler(pool *pgxpool.Pool, vectorStore *search.VectorStore, profiles func() []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		tag := strings.TrimSpace(c.Query("tag"))
		if tag == "" || tag == "tagme" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Choose a tag other than tagme."})
			return
		}
		ctx := c.Request.Context()
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			tagLearningError(c, err)
			return
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		cursor := c.Query("cursor")
		var activeProfiles []string
		if profiles != nil {
			activeProfiles = profiles()
		}
		profile, err := search.TagReviewProfile(ctx, tx, tag, cursor, activeProfiles)
		if err != nil {
			tagLearningError(c, err)
			return
		}
		filter, err := db.ActiveHiddenTagFilterValue(ctx, tx)
		if err != nil {
			tagLearningError(c, err)
			return
		}
		repLimit := 0
		if cursor == "" {
			repLimit = 4
		}
		examples, items, next, err := vectorStore.TagReviewPage(ctx, tx, tag, profile, filter, repLimit, 40, cursor)
		if err != nil {
			tagLearningError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"representatives": mediaResponses(examples, true),
			"media":           mediaResponses(items, true),
			"next_cursor":     next,
		})
	}
}

func listTagsHandler(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		tags, err := db.ListTags(c.Request.Context(), pool, "", 0)
		if err != nil {
			log.Printf("list tags: %v", err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		c.JSON(http.StatusOK, gin.H{"tags": makeTagSummaries(tags)})
	}
}

func suggestTagsHandler(pool *pgxpool.Pool) gin.HandlerFunc {
	return func(c *gin.Context) {
		prefix := strings.TrimSpace(c.Query("q"))
		if prefix == "" {
			c.JSON(http.StatusOK, gin.H{"tags": []tagSummary{}})
			return
		}

		tags, err := db.ListTags(c.Request.Context(), pool, prefix, 10)
		if err != nil {
			log.Printf("suggest tags %q: %v", prefix, err)
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}

		c.JSON(http.StatusOK, gin.H{"tags": makeTagSummaries(tags)})
	}
}

func makeTagSummaries(tags []db.Tag) []tagSummary {
	summaries := make([]tagSummary, 0, len(tags))
	for _, t := range tags {
		summaries = append(summaries, tagSummary{Name: t.Name, Count: t.Count})
	}
	return summaries
}
