package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"era/booru/internal/tagmodel"
	pgvector "github.com/pgvector/pgvector-go"
)

func TestTagScorerRevisionRefreshAndDynamicDimensions(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()

	const dims = 16
	vec := func(x, y float32) pgvector.Vector {
		v := make([]float32, dims)
		v[0] = x
		v[1] = y
		return pgvector.NewVector(v)
	}

	profile := fmt.Sprintf("scorer-profile-%d", time.Now().UnixNano())
	tag := fmt.Sprintf("scorer-tag-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag) })

	a := tagTestMedia(t, pool, "scorer-a", nil)
	b := tagTestMedia(t, pool, "scorer-b", nil)
	if err := SetMediaTags(ctx, pool, a, []string{tag}); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, pool, a, "generation", DefaultEmbeddingSpace, vec(1, 0), profile); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, pool, b, "generation", DefaultEmbeddingSpace, vec(1, 0), profile); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}

	scorer := NewTagScorer(pool)
	if err := scorer.Warm(ctx, profile); err != nil {
		t.Fatal(err)
	}
	initialRev := scorer.Revision()
	if initialRev < 0 {
		t.Fatalf("expected initialized revision, got %d", initialRev)
	}

	recs, err := scorer.RecommendTags(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if !recs.EmbeddingReady || len(recs.LowEvidence) != 1 || recs.LowEvidence[0].Name != tag || math.Abs(recs.LowEvidence[0].Score-1) > 1e-4 {
		t.Fatalf("unexpected initial recommendations: %+v", recs)
	}

	// Updating tag associations and syncing must bump tag_scorer_state.revision
	// and transparently refresh the cached matrix on the next query.
	c := tagTestMedia(t, pool, "scorer-c", nil)
	if err := SetMediaTags(ctx, pool, c, []string{tag}); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, pool, c, "generation", DefaultEmbeddingSpace, vec(0, 1), profile); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}

	updated, err := scorer.RecommendTags(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if scorer.Revision() <= initialRev {
		t.Fatalf("expected revision to advance past %d, got %d", initialRev, scorer.Revision())
	}
	wantScore := 1 / math.Sqrt(2)
	if len(updated.LowEvidence) != 1 || math.Abs(updated.LowEvidence[0].Score-wantScore) > 1e-3 {
		t.Fatalf("expected updated centroid score %.4f after stats sync, got %+v", wantScore, updated.LowEvidence)
	}

	// Manual Invalidate clears cached state and reloads on next query.
	scorer.Invalidate()
	if scorer.Revision() != -1 {
		t.Fatalf("expected revision -1 after Invalidate, got %d", scorer.Revision())
	}
	reloaded, err := scorer.RecommendTags(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.LowEvidence) != 1 || math.Abs(reloaded.LowEvidence[0].Score-wantScore) > 1e-3 {
		t.Fatalf("unexpected recommendations after Invalidate: %+v", reloaded.LowEvidence)
	}
}

func TestBeginClassifierRebuildAndFitNextClassifierNoDeadlock(t *testing.T) {
	pool := tagTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	vec := func(x, y float32) pgvector.Vector {
		v := make([]float32, 8)
		v[0] = x
		v[1] = y
		return pgvector.NewVector(v)
	}

	profile := fmt.Sprintf("nodeadlock-profile-%d", time.Now().UnixNano())
	tag := fmt.Sprintf("nodeadlock-tag-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag) })

	for i := range tagmodel.MinimumPositives + 2 {
		id := tagTestMedia(t, pool, fmt.Sprintf("nd-pos-%d", i), nil)
		if err := SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
			t.Fatal(err)
		}
		if err := CompleteEmbedding(ctx, pool, id, "generation", DefaultEmbeddingSpace, vec(1, float32(i)*0.01), profile); err != nil {
			t.Fatal(err)
		}
	}
	neg := tagTestMedia(t, pool, "nd-neg", nil)
	if err := CompleteEmbedding(ctx, pool, neg, "generation", DefaultEmbeddingSpace, vec(-1, 0), profile); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		base := time.Now().UnixNano()
		for i := range 10 {
			if err := BeginClassifierRebuild(ctx, pool, base+int64(i)+1, "", 0); err != nil {
				errCh <- fmt.Errorf("rebuild %d: %w", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 20 {
			if _, err := FitNextClassifier(ctx, pool, false); err != nil && !errors.Is(err, ErrClassifierBusy) {
				errCh <- fmt.Errorf("fit %d: %w", i, err)
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestAdoptLegacyProfileIsolatesWidthAndPreservesRepairEligibility(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()

	vecOf := func(dims int, x float32) pgvector.Vector {
		v := make([]float32, dims)
		v[0] = x
		return pgvector.NewVector(v)
	}

	profile := fmt.Sprintf("adopt-4d-%d", time.Now().UnixNano())
	tag := fmt.Sprintf("adopt-tag-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag) })

	legacy768 := tagTestMedia(t, pool, "legacy-768", nil)
	legacy4 := tagTestMedia(t, pool, "legacy-4", nil)
	active4 := tagTestMedia(t, pool, "active-4", nil)
	for _, id := range []string{legacy768, legacy4, active4} {
		if err := SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
			t.Fatal(err)
		}
	}
	if err := CompleteEmbedding(ctx, pool, legacy768, "generation", DefaultEmbeddingSpace, vecOf(768, 1), ""); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, pool, legacy4, "generation", DefaultEmbeddingSpace, vecOf(4, 1), ""); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, pool, active4, "generation", DefaultEmbeddingSpace, vecOf(4, 1), profile); err != nil {
		t.Fatal(err)
	}

	if err := BeginClassifierRebuild(ctx, pool, time.Now().UnixNano(), profile, 4); err != nil {
		t.Fatalf("legacy adoption failed: %v", err)
	}

	var goodProfile, badProfile, badStatus string
	var badHasValue bool
	if err := pool.QueryRow(ctx, `SELECT profile FROM media_embedding WHERE media_id=$1 AND space_id=$2`, legacy4, DefaultEmbeddingSpace).Scan(&goodProfile); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT profile, status, value IS NOT NULL FROM media_embedding WHERE media_id=$1 AND space_id=$2`, legacy768, DefaultEmbeddingSpace).Scan(&badProfile, &badStatus, &badHasValue); err != nil {
		t.Fatal(err)
	}
	if goodProfile != profile {
		t.Fatalf("expected compatible legacy row to adopt %q, got %q", profile, goodProfile)
	}
	if badProfile != "" || badStatus != "failed" || badHasValue {
		t.Fatalf("expected incompatible legacy row to remain unprofiled and queued for repair, got profile=%q status=%q hasValue=%v", badProfile, badStatus, badHasValue)
	}

	var posCount int64
	if err := pool.QueryRow(ctx, `SELECT positive_count FROM tag_statistics s JOIN tag t ON t.id=s.tag_id WHERE t.name=$1 AND s.profile=$2`, tag, profile).Scan(&posCount); err != nil || posCount != 2 {
		t.Fatalf("expected 2 compatible positives in tag_statistics, got %d (err=%v)", posCount, err)
	}

	if err := BeginClassifierRebuild(ctx, pool, time.Now().UnixNano(), profile, 8); err == nil {
		t.Fatal("expected conflicting legacy profile width to be rejected")
	}
}

func TestMixedWidthUnprofiledVectorsSkippedInAggregates(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()

	vecOf := func(dims int, x float32) pgvector.Vector {
		v := make([]float32, dims)
		v[0] = x
		return pgvector.NewVector(v)
	}

	tag := fmt.Sprintf("unprofiled-mixed-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag) })

	m4 := tagTestMedia(t, pool, "unprofiled-4", nil)
	m768 := tagTestMedia(t, pool, "unprofiled-768", nil)
	if err := CompleteEmbedding(ctx, pool, m4, "generation", DefaultEmbeddingSpace, vecOf(4, 1), ""); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, pool, m768, "generation", DefaultEmbeddingSpace, vecOf(768, 1), ""); err != nil {
		t.Fatal(err)
	}
	if err := SetMediaTags(ctx, pool, m4, []string{tag}); err != nil {
		t.Fatal(err)
	}
	if err := SetMediaTags(ctx, pool, m768, []string{tag}); err != nil {
		t.Fatal(err)
	}
	if err := SetTagFeedback(ctx, pool, m4, tag, "reject"); err != nil {
		t.Fatal(err)
	}

	// Simulate a pre-existing unprofiled dirty marker in addition to edit tracking.
	if _, err := pool.Exec(ctx, `INSERT INTO dirty_tag_statistics (tag_id, space_id, profile)
SELECT id, $2, '' FROM tag WHERE name=$1 ON CONFLICT (tag_id, space_id, profile) DO UPDATE SET revision=dirty_tag_statistics.revision+1`, tag, DefaultEmbeddingSpace); err != nil {
		t.Fatal(err)
	}

	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatalf("incremental sync failed with mixed unprofiled vectors: %v", err)
	}
	if err := RebuildTagStatistics(ctx, pool); err != nil {
		t.Fatalf("full rebuild failed with mixed unprofiled vectors: %v", err)
	}

	var statsCount, dirtyCount int
	if err := pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM tag_statistics s JOIN tag t ON t.id=s.tag_id WHERE t.name=$1 AND s.profile=''),
(SELECT count(*) FROM dirty_tag_statistics d JOIN tag t ON t.id=d.tag_id WHERE t.name=$1)`, tag).Scan(&statsCount, &dirtyCount); err != nil {
		t.Fatal(err)
	}
	if statsCount != 0 || dirtyCount != 0 {
		t.Fatalf("expected unprofiled vectors to be skipped without lingering stats or dirty rows: stats=%d dirty=%d", statsCount, dirtyCount)
	}
}
