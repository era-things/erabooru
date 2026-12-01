package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	"github.com/jackc/pgx/v5"
	pgvector "github.com/pgvector/pgvector-go"
)

func TestVectorSearchGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	items, next, err := SimilarMediaByVector(ctx, nil, "", []float32{1, 0}, 0, "", "", "")
	if err != nil || len(items) != 0 || next != "" {
		t.Fatalf("limit<=0: items=%v next=%q err=%v", items, next, err)
	}
	items, next, err = SimilarMediaByVector(ctx, nil, "", nil, 10, "", "", "")
	if err != nil || len(items) != 0 || next != "" {
		t.Fatalf("empty query: items=%v next=%q err=%v", items, next, err)
	}
	if _, _, err := SimilarMediaByVector(ctx, nil, "", []float32{1, 0}, 10, "not-base64!", "", ""); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("expected ErrInvalidCursor, got %v", err)
	}

	items, next, err = TagReviewMedia(ctx, nil, "cat", "p", "", false, 0, "")
	if err != nil || len(items) != 0 || next != "" {
		t.Fatalf("tag review limit<=0: items=%v next=%q err=%v", items, next, err)
	}
	if _, _, err := TagReviewMedia(ctx, nil, "cat", "p", "", false, 10, "not-base64!"); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("tag review expected ErrInvalidCursor, got %v", err)
	}
}

func TestSimilarMediaSelectiveFilterPagination(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := db.Open(ctx, &config.Config{PostgresDSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("sel-%d", time.Now().UnixNano())
	tag := prefix + "-match"
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM media WHERE id LIKE $1`, prefix+"%")
		pool.Exec(context.Background(), `DELETE FROM tag WHERE name = $1`, tag)
	})

	// Create tied and distinct ready embeddings, with only a selective subset tagged.
	wantIDs := make([]string, 0, 5)
	for i := range 9 {
		id := fmt.Sprintf("%s-%02d", prefix, i)
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := db.InsertQueuedMedia(ctx, tx, id, "gen", "a.png", 10, time.Now()); err != nil {
				return err
			}
			if err := db.CompleteIngestionTx(ctx, tx, db.Media{ID: id, Generation: "gen", Format: "png", Width: 10, Height: 10, Size: 10}); err != nil {
				return err
			}
			_, err := db.QueueEmbeddingTx(ctx, tx, id, "gen", db.DefaultEmbeddingSpace)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		vec := make([]float32, db.EmbeddingDimensions)
		if i < 4 {
			vec[0] = 1
		} else {
			vec[0], vec[1] = 0.6, 0.8
		}
		if err := db.CompleteEmbedding(ctx, pool, id, "gen", db.DefaultEmbeddingSpace, pgvector.NewVector(vec), "test-profile"); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			if err := db.SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
				t.Fatal(err)
			}
			wantIDs = append(wantIDs, id)
		}
	}

	query := make([]float32, db.EmbeddingDimensions)
	query[0] = 1

	var gotIDs []string
	cursor := ""
	for range 10 {
		page, next, err := SimilarMediaByVector(ctx, pool, db.DefaultEmbeddingSpace, query, 2, cursor, "", tag)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page {
			gotIDs = append(gotIDs, item.ID)
		}
		cursor = next
		if cursor == "" {
			break
		}
	}
	if cursor != "" {
		t.Fatalf("pagination did not terminate: %q", cursor)
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("got=%v, want=%v", gotIDs, wantIDs)
	}
}

func TestQueryVectorShortlistFallsBackOnUnderfill(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := db.Open(ctx, &config.Config{PostgresDSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	err = db.WithReadTx(ctx, pool, func(tx pgx.Tx) error {
		// Simulate HNSW returning fewer than limit+1 rows (e.g. hitting max_scan_tuples)
		// while exactSQL finds the remaining matches.
		knnSQL := `SELECT 'a'::text, 'gen'::text, ''::text, 'png'::text, 10, 10, NULL::int, 1::bigint, now(), -1.0::float8 WHERE false`
		exactSQL := `SELECT 'id-' || i::text, 'gen'::text, ''::text, 'png'::text, 10, 10, NULL::int, 1::bigint, now(), (-1.0 + i*0.1)::float8
FROM generate_series(1, 3) i ORDER BY i`
		items, err := queryVectorShortlist(ctx, tx, 2, knnSQL, exactSQL, nil, scanSimilarRow)
		if err != nil {
			return err
		}
		if len(items) != 2 || items[0].ID != "id-1" || items[1].ID != "id-2" {
			t.Fatalf("shortlist fallback failed: items=%+v", items)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
