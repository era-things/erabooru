package db

import (
	"context"
	"errors"
	"math"
	"testing"

	pgvector "github.com/pgvector/pgvector-go"
)

func TestEmbeddingVectorStorageAndNormalization(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()
	id := tagTestMedia(t, pool, "vector-metadata", nil)

	check := func(wantDims *int, wantNorm *float64) {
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
		if norm == nil || dimensions == nil || *dimensions != *wantDims || math.Abs(*norm-*wantNorm) > 1e-2 {
			t.Fatalf("incorrect vector metadata: norm=%v (want %v), dimensions=%v (want %v)", norm, *wantNorm, dimensions, *wantDims)
		}
	}

	check(nil, nil)

	vecOf := func(dims int, x, y float32) pgvector.Vector {
		v := make([]float32, dims)
		v[0] = x
		v[1] = y
		return pgvector.NewVector(v)
	}

	for _, example := range []struct {
		profile string
		dims    int
		x, y    float32
		norm    float64
	}{
		{"test-profile-4", 4, 3, 4, 1},
		{"test-profile-1152", 1152, 0, 2, 1},
	} {
		if _, err := pool.Exec(ctx, `UPDATE media_embedding SET status='queued' WHERE media_id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if err := CompleteEmbedding(ctx, pool, id, "generation", DefaultEmbeddingSpace, vecOf(example.dims, example.x, example.y), example.profile); err != nil {
			t.Fatal(err)
		}
		check(&example.dims, &example.norm)
	}

	// Zero-norm vectors must be rejected at write time without modifying stored vectors.
	if _, err := pool.Exec(ctx, `UPDATE media_embedding SET status='queued', value=NULL WHERE media_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, pool, id, "generation", DefaultEmbeddingSpace, vecOf(768, 0, 0), "test-profile-768"); !errors.Is(err, ErrInvalidEmbedding) {
		t.Fatalf("expected ErrInvalidEmbedding for zero vector, got %v", err)
	}
	check(nil, nil)

	// One profile must reject mismatched vector widths at write time.
	if _, err := pool.Exec(ctx, `UPDATE media_embedding SET status='queued' WHERE media_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, pool, id, "generation", DefaultEmbeddingSpace, vecOf(8, 1, 0), "test-profile-4"); err == nil {
		t.Fatal("accepted mismatched vector dimension for existing embedding profile")
	}

	if _, err := pool.Exec(ctx, `UPDATE media_embedding SET status='ready', value=NULL WHERE media_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	check(nil, nil)
}
