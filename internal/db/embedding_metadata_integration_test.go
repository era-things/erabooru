package db

import (
	"context"
	"math"
	"testing"

	pgvector "github.com/pgvector/pgvector-go"
)

func TestEmbeddingVectorStorageAndNormalization(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()
	id := tagTestMedia(t, pool, "vector-metadata", nil)

	check := func(wantNorm *float64) {
		t.Helper()
		var norm *float64
		var dimensions *int
		if err := pool.QueryRow(ctx, `SELECT l2_norm(value)::float8, vector_dims(value) FROM media_embedding WHERE media_id=$1 AND space_id=$2`, id, DefaultEmbeddingSpace).Scan(&norm, &dimensions); err != nil {
			t.Fatal(err)
		}
		if wantNorm == nil {
			if norm != nil || dimensions != nil {
				t.Fatalf("pending embedding metadata: norm=%v, dimensions=%v", norm, dimensions)
			}
			return
		}
		if norm == nil || dimensions == nil || *dimensions != EmbeddingDimensions || math.Abs(*norm-*wantNorm) > 1e-2 {
			t.Fatalf("incorrect vector metadata: norm=%v (want %v), dimensions=%v", norm, *wantNorm, dimensions)
		}
	}

	check(nil)

	// halfvec(768) must reject mismatched dimensions at the column type boundary.
	if _, err := pool.Exec(ctx, `UPDATE media_embedding SET value=$2 WHERE media_id=$1`, id, pgvector.NewHalfVector([]float32{1, 2})); err == nil {
		t.Fatal("accepted mismatched vector dimension")
	}

	for _, example := range []struct {
		x, y float32
		norm float64
	}{{3, 4, 1}, {0, 2, 1}, {0, 0, 0}} {
		if _, err := pool.Exec(ctx, `UPDATE media_embedding SET status='queued' WHERE media_id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if err := CompleteEmbedding(ctx, pool, id, "generation", DefaultEmbeddingSpace, tagTestVector(example.x, example.y), "test-profile"); err != nil {
			t.Fatal(err)
		}
		check(&example.norm)
	}

	if _, err := pool.Exec(ctx, `UPDATE media_embedding SET value=NULL WHERE media_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	check(nil)
}
