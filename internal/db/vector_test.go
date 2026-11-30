package db

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	pgvector "github.com/pgvector/pgvector-go"
)

func TestNormalizeVectorAndStoredHalfVector(t *testing.T) {
	t.Parallel()

	unit, norm := NormalizeVector([]float32{3, 4, 0})
	if math.Abs(norm-5) > 1e-6 {
		t.Fatalf("expected norm 5, got %v", norm)
	}
	if math.Abs(float64(unit[0])-0.6) > 1e-6 || math.Abs(float64(unit[1])-0.8) > 1e-6 || unit[2] != 0 {
		t.Fatalf("unexpected normalized vector: %v", unit)
	}

	half := toStoredHalfVector(pgvector.NewVector([]float32{3, 4, 0}))
	if got := half.Slice(); math.Abs(float64(got[0])-0.6) > 1e-3 || math.Abs(float64(got[1])-0.8) > 1e-3 {
		t.Fatalf("unexpected half vector: %v", got)
	}

	for _, bad := range [][]float32{
		{0, 0, 0},
		{float32(math.NaN()), 1},
		{float32(math.Inf(1)), 1},
	} {
		out, norm := NormalizeVector(bad)
		if norm != 0 {
			t.Fatalf("expected zero norm for %v", bad)
		}
		for _, v := range out {
			if v != 0 {
				t.Fatalf("expected zeroed output for invalid input %v, got %v", bad, out)
			}
		}
	}
}

func TestParsePgvectorIterativeScan(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		version string
		want    bool
		wantErr bool
	}{
		{"0.7.0", false, false},
		{"0.7.4", false, false},
		{"0.8.0", true, false},
		{"0.8.1-dev", true, false},
		{"1.0.0", true, false},
		{"", false, true},
		{"0", false, true},
		{"invalid", false, true},
	} {
		got, err := parsePgvectorIterativeScan(tc.version)
		if (err != nil) != tc.wantErr {
			t.Fatalf("version %q: err=%v, wantErr=%v", tc.version, err, tc.wantErr)
		}
		if !tc.wantErr && got != tc.want {
			t.Fatalf("version %q: got=%v, want=%v", tc.version, got, tc.want)
		}
	}
}

func TestConcurrentNewTagAssignment(t *testing.T) {
	pool := tagTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tag := fmt.Sprintf("concurrent-tag-%d", time.Now().UnixNano())
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag) })

	const workers = 6
	ids := make([]string, workers)
	for i := range workers {
		ids[i] = tagTestMedia(t, pool, fmt.Sprintf("concurrent-%d", i), nil)
	}

	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(mediaID string) {
			defer wg.Done()
			<-start
			errs <- SetMediaTags(ctx, pool, mediaID, []string{tag})
		}(id)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent SetMediaTags failed: %v", err)
		}
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_tag mt JOIN tag t ON t.id = mt.tag_id WHERE t.name = $1`, tag).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != workers {
		t.Fatalf("lost concurrent tag assignments: got %d, want %d", count, workers)
	}
}
