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

	items, next, err := SimilarMediaByVector(ctx, nil, "", []float32{1, 0}, nil, 0, "", "", "")
	if err != nil || len(items) != 0 || next != "" {
		t.Fatalf("limit<=0: items=%v next=%q err=%v", items, next, err)
	}
	items, next, err = SimilarMediaByVector(ctx, nil, "", nil, nil, 10, "", "", "")
	if err != nil || len(items) != 0 || next != "" {
		t.Fatalf("empty query: items=%v next=%q err=%v", items, next, err)
	}
	items, next, err = SimilarMediaByVector(ctx, nil, "", []float32{0, 0, 0}, nil, 10, "", "", "")
	if err != nil || len(items) != 0 || next != "" {
		t.Fatalf("zero query: items=%v next=%q err=%v", items, next, err)
	}
	if _, _, err := SimilarMediaByVector(ctx, nil, "", []float32{1, 0}, nil, 10, "not-base64!", "", ""); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("expected ErrInvalidCursor, got %v", err)
	}
	if _, _, err := SearchMedia(ctx, nil, "", 10, "not-base64!"); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("search expected ErrInvalidCursor, got %v", err)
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
	profile := prefix + "-profile"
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
		vec := make([]float32, 4)
		if i < 4 {
			vec[0] = 1
		} else {
			vec[0], vec[1] = 0.6, 0.8
		}
		if err := db.CompleteEmbedding(ctx, pool, id, "gen", db.DefaultEmbeddingSpace, pgvector.NewVector(vec), profile); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			if err := db.SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
				t.Fatal(err)
			}
			wantIDs = append(wantIDs, id)
		}
	}

	query := make([]float32, 4)
	query[0] = 1

	var gotIDs []string
	cursor := ""
	for range 10 {
		page, next, err := SimilarMediaByVector(ctx, pool, db.DefaultEmbeddingSpace, query, []string{profile}, 2, cursor, "", tag)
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

func TestSimilarMediaProfileAndDimensionIsolation(t *testing.T) {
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

	prefix := fmt.Sprintf("profile-iso-%d", time.Now().UnixNano())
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

	vipsProfile := prefix + "-model-a-vips"
	ffmpegProfile := prefix + "-model-a-ffmpeg"
	otherProfile := prefix + "-model-other"
	bProfile := prefix + "-model-b"

	vipsID := seed("a-vips", vipsProfile, []float32{1, 0, 0, 0})
	ffmpegID := seed("a-ffmpeg", ffmpegProfile, []float32{0.8, 0.6, 0, 0})
	// Same dimension, incompatible model profile: must not mix into model-a results.
	_ = seed("other-4d", otherProfile, []float32{1, 0, 0, 0})
	// Different dimension (8-D vs 4-D): must never cause a pgvector dimension error.
	diffDimID := seed("b-8d", bProfile, []float32{1, 0, 0, 0, 0, 0, 0, 0})

	items, next, err := SimilarMediaByVector(ctx, pool, db.DefaultEmbeddingSpace, []float32{1, 0, 0, 0}, []string{vipsProfile, ffmpegProfile}, 10, "", "", tag)
	if err != nil {
		t.Fatalf("SimilarMediaByVector failed: %v", err)
	}
	if next != "" || len(items) != 2 || items[0].ID != vipsID || items[1].ID != ffmpegID {
		t.Fatalf("unexpected compatible profile matches: items=%+v next=%q", items, next)
	}

	// Searching within the 8-D profile ignores the 4-D rows without errors.
	bItems, bNext, err := SimilarMediaByVector(ctx, pool, db.DefaultEmbeddingSpace, []float32{1, 0, 0, 0, 0, 0, 0, 0}, []string{bProfile}, 10, "", "", tag)
	if err != nil {
		t.Fatalf("8-D SimilarMediaByVector failed: %v", err)
	}
	if bNext != "" || len(bItems) != 1 || bItems[0].ID != diffDimID {
		t.Fatalf("unexpected 8-D results: items=%+v next=%q", bItems, bNext)
	}
}
