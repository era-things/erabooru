package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	"era/booru/internal/search"
	"github.com/gin-gonic/gin"
	pgvector "github.com/pgvector/pgvector-go"
)

func TestPreviewsMediaVectorProfileIsolation(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := db.Open(ctx, &config.Config{PostgresDSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	prefix := fmt.Sprintf("api-vec-%d", time.Now().UnixNano())
	tag := prefix + "-tag"
	var createdIDs []string
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media WHERE id = ANY($1)`, createdIDs)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name = $1`, tag)
	})

	seed := func(suffix, profile string, vec []float32) string {
		id := prefix + "-" + suffix
		createdIDs = append(createdIDs, id)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.InsertQueuedMedia(ctx, tx, id, "gen", suffix+".png", 10, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteIngestionTx(ctx, tx, db.Media{ID: id, Generation: "gen", Format: "png", Width: 10, Height: 10, Size: 10}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.QueueEmbeddingTx(ctx, tx, id, "gen", db.DefaultEmbeddingSpace); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if started, err := db.StartEmbedding(ctx, pool, id, "gen", db.DefaultEmbeddingSpace); err != nil || !started {
			t.Fatalf("start embedding: started=%v err=%v", started, err)
		}
		if err := db.CompleteEmbedding(ctx, pool, id, "gen", db.DefaultEmbeddingSpace, pgvector.NewVector(vec), profile); err != nil {
			t.Fatal(err)
		}
		if err := db.SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	sourceID := seed("src", prefix+"-model-a", []float32{1, 0, 0, 0})
	sameProfileID := seed("same", prefix+"-model-a", []float32{0.8, 0.6, 0, 0})
	_ = seed("other", prefix+"-model-b", []float32{1, 0, 0, 0})
	_ = seed("diffdim", prefix+"-model-c", []float32{1, 0, 0, 0, 0, 0, 0, 0})

	r := gin.New()
	r.GET("/api/media/previews", listPreviewsHandler(pool, search.NewVectorStore(), nil, nil, nil, nil))

	res := httptest.NewRecorder()
	r.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/media/previews?q="+tag+"&vector_q=media:"+sourceID, nil))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}

	var payload struct {
		Media []struct {
			ID string `json:"id"`
		} `json:"media"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Media) != 1 || payload.Media[0].ID != sameProfileID {
		t.Fatalf("expected only matching profile item %q, got %+v", sameProfileID, payload.Media)
	}

	for _, target := range []string{
		"/api/media/previews?cursor=not-base64!",
		"/api/media/previews?q=" + tag + "&vector_q=media:" + sourceID + "&cursor=not-base64!",
	} {
		invalidRes := httptest.NewRecorder()
		r.ServeHTTP(invalidRes, httptest.NewRequest(http.MethodGet, target, nil))
		if invalidRes.Code != http.StatusBadRequest {
			t.Fatalf("%s returned status %d: %s", target, invalidRes.Code, invalidRes.Body.String())
		}
	}
}
