package search

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
)

func TestSingleStatementWhereSQLIntegration(t *testing.T) {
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
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("where-stmt-%d", time.Now().UnixNano())
	tagKeep := prefix + "-keep"
	tagDrop := prefix + "-drop"
	idKeep := prefix + "-1"
	idDrop := prefix + "-2"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media WHERE id = ANY($1)`, []string{idKeep, idDrop})
		_, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name = ANY($1)`, []string{tagKeep, tagDrop})
	})

	for _, entry := range []struct {
		id   string
		tags []string
	}{
		{idKeep, []string{tagKeep}},
		{idDrop, []string{tagKeep, tagDrop}},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.InsertQueuedMedia(ctx, tx, entry.id, "gen", entry.id+".png", 10, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteIngestionTx(ctx, tx, db.Media{ID: entry.id, Generation: "gen", Format: "png", Width: 100, Height: 100, Size: 10}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := db.SetMediaTags(ctx, pool, entry.id, entry.tags); err != nil {
			t.Fatal(err)
		}
	}

	items, _, err := SearchMedia(ctx, pool, tagKeep+" -"+tagDrop+" -missing-neg-tag width>=50", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != idKeep {
		t.Fatalf("SearchMedia mismatch: got %+v", items)
	}

	missing, _, err := SearchMedia(ctx, pool, tagKeep+" nonexistent-pos-tag", 10, "")
	if err != nil || len(missing) != 0 {
		t.Fatalf("expected empty slice for missing positive tag, got %+v err=%v", missing, err)
	}

	contradiction, _, err := SearchMedia(ctx, pool, tagKeep+" -"+tagKeep, 10, "")
	if err != nil || len(contradiction) != 0 {
		t.Fatalf("expected empty slice for contradictory tag filter, got %+v err=%v", contradiction, err)
	}

	randContradiction, _, err := RandomMedia(ctx, pool, tagKeep+" -"+tagKeep, "seed", 10, "")
	if err != nil || len(randContradiction) != 0 {
		t.Fatalf("expected empty random slice for contradictory tag filter, got %+v err=%v", randContradiction, err)
	}
}
