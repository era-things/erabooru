package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/tagmodel"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
)

func tagTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	pool, err := Open(context.Background(), &config.Config{PostgresDSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestLegacyProfileRebuildLockOrder(t *testing.T) {
	pool := tagTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wasDirty bool
	if err := pool.QueryRow(ctx, "SELECT pool_dirty FROM tag_statistics_state").Scan(&wasDirty); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE tag_statistics_state SET pool_dirty=false"); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(context.WithoutCancel(ctx), "UPDATE tag_statistics_state SET pool_dirty=$1", wasDirty)
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(context.WithoutCancel(ctx))
	if err := LockMediaTx(ctx, writer, "legacy-rebuild-test"); err != nil {
		t.Fatal(err)
	}

	id := time.Now().UnixNano()
	rebuild := make(chan error, 1)
	go func() { rebuild <- BeginClassifierRebuild(ctx, pool, id, fmt.Sprintf("legacy-test-%d", id), 768) }()
	for {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks
WHERE locktype='advisory' AND classid=0 AND objid=$1::oid AND NOT granted)`, legacyProfileLock).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	writerErr := markClassifierPoolDirtyTx(ctx, writer)
	_ = writer.Rollback(context.WithoutCancel(ctx))
	if rebuildErr := <-rebuild; writerErr != nil || rebuildErr != nil {
		t.Fatalf("concurrent writer: %v, classifier rebuild: %v", writerErr, rebuildErr)
	}
}

func tagTestVector(x, y float32) pgvector.Vector {
	v := make([]float32, 768)
	v[0] = x
	v[1] = y
	return pgvector.NewVector(v)
}

func tagTestMedia(t *testing.T, pool *pgxpool.Pool, name string, value *pgvector.Vector) string {
	t.Helper()
	ctx := context.Background()
	id := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := InsertQueuedMedia(ctx, tx, id, "generation", "example.png", 10, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := CompleteIngestionTx(ctx, tx, Media{ID: id, Generation: "generation", Format: "png", Width: 10, Height: 10, Size: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := QueueEmbeddingTx(ctx, tx, id, "generation", DefaultEmbeddingSpace); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if value != nil {
		if err := CompleteEmbedding(ctx, pool, id, "generation", DefaultEmbeddingSpace, *value, "test-profile"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		defer tx.Rollback(ctx)
		if _, err := MarkDeletedTx(ctx, tx, id); err != nil {
			t.Error(err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			t.Error(err)
		}
		pool.Exec(ctx, `DELETE FROM deleted_media WHERE id=$1`, id)
	})
	return id
}

func TestTagStatisticsLifecycle(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()
	tag := fmt.Sprintf("stats-%d", time.Now().UnixNano())
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tag WHERE name=$1`, tag) })
	v1, v2 := tagTestVector(1, 0), tagTestVector(0, 1)
	a := tagTestMedia(t, pool, "stats-a", &v1)
	b := tagTestMedia(t, pool, "stats-b", nil)
	check := func(positive, negative int64, wantPos, wantNeg []float32) {
		t.Helper()
		var pc, nc int64
		var pos, neg *pgvector.Vector
		if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
			t.Fatal(err)
		}
		err := pool.QueryRow(ctx, `SELECT positive_count,negative_count,positive_sum,negative_sum FROM tag_statistics s JOIN tag t ON t.id=s.tag_id WHERE t.name=$1`, tag).Scan(&pc, &nc, &pos, &neg)
		if err != nil {
			t.Fatal(err)
		}
		if pc != positive || nc != negative {
			t.Fatalf("counts=(%d,%d), want (%d,%d)", pc, nc, positive, negative)
		}
		for _, pair := range []struct {
			got  *pgvector.Vector
			want []float32
		}{{pos, wantPos}, {neg, wantNeg}} {
			if pair.want == nil {
				if pair.got != nil {
					t.Fatalf("expected NULL sum, got %v", pair.got)
				}
				continue
			}
			if pair.got == nil || !slices.Equal(pair.got.Slice()[:2], pair.want) {
				t.Fatalf("wrong vector: %v, want first coordinates %v", pair.got, pair.want)
			}
		}
	}
	if err := SetMediaTags(ctx, pool, a, []string{tag, "tagme"}); err != nil {
		t.Fatal(err)
	}
	if err := SetMediaTags(ctx, pool, b, []string{tag}); err != nil {
		t.Fatal(err)
	}
	check(1, 0, []float32{1, 0}, nil)
	if err := CompleteEmbedding(ctx, pool, b, "generation", DefaultEmbeddingSpace, v2, "test-profile"); err != nil {
		t.Fatal(err)
	}
	check(2, 0, []float32{1, 1}, nil)
	if err := SetMediaTags(ctx, pool, b, []string{tag, tag}); err != nil {
		t.Fatal(err)
	}
	check(2, 0, []float32{1, 1}, nil)
	for i := 0; i < 2; i++ {
		if err := SetTagFeedback(ctx, pool, b, tag, "reject"); err != nil {
			t.Fatal(err)
		}
	}
	check(1, 1, []float32{1, 0}, []float32{0, 1})
	if err := SetTagFeedback(ctx, pool, b, tag, "clear"); err != nil {
		t.Fatal(err)
	}
	check(1, 0, []float32{1, 0}, nil)
	if err := SetTagFeedback(ctx, pool, b, tag, "reject"); err != nil {
		t.Fatal(err)
	}
	if err := SetMediaTags(ctx, pool, b, []string{tag}); err != nil {
		t.Fatal(err)
	}
	check(2, 0, []float32{1, 1}, nil)
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	result, err := RecommendTags(ctx, pool, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Negative) != 0 {
		t.Fatal("manual tag addition retained negative feedback")
	}
	// A failed transaction changes neither source records nor aggregates.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = withDirtyMediaTagsTx(ctx, tx, b, func() error {
		_, err := tx.Exec(ctx, `DELETE FROM media_tag WHERE media_id=$1`, b)
		if err != nil {
			return err
		}
		return errors.New("injected failure")
	})
	if err == nil {
		t.Fatal("expected rollback error")
	}
	tx.Rollback(ctx)
	check(2, 0, []float32{1, 1}, nil)
	// Replacing an embedding removes its old contribution until the new one is ready.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := LockMediaTx(ctx, tx, b); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media SET generation='replacement' WHERE id=$1`, b); err != nil {
		t.Fatal(err)
	}
	if _, err := QueueEmbeddingTx(ctx, tx, b, "replacement", DefaultEmbeddingSpace); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	check(1, 0, []float32{1, 0}, nil)
	if err := CompleteEmbedding(ctx, pool, b, "replacement", DefaultEmbeddingSpace, v1, "test-profile"); err != nil {
		t.Fatal(err)
	}
	check(2, 0, []float32{2, 0}, nil)
	if err := SetTagFeedback(ctx, pool, b, tag, "reject"); err != nil {
		t.Fatal(err)
	}
	if err := RebuildTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	check(1, 1, []float32{1, 0}, []float32{1, 0})
	// Corrupted accumulated data is repaired from the source records.
	if _, err := pool.Exec(ctx, `UPDATE tag_statistics SET positive_count=42 WHERE tag_id=(SELECT id FROM tag WHERE name=$1)`, tag); err != nil {
		t.Fatal(err)
	}
	if err := RebuildTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	check(1, 1, []float32{1, 0}, []float32{1, 0})
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := MarkDeletedTx(ctx, tx, a); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	check(0, 1, nil, []float32{1, 0})
	var count int
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tag_statistics s JOIN tag t ON t.id=s.tag_id WHERE t.name='tagme'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("tagme was learned: count=%d err=%v", count, err)
	}
	if err := SetTagFeedback(ctx, pool, b, "tagme", "reject"); !errors.Is(err, ErrInvalidTagFeedback) {
		t.Fatalf("tagme feedback accepted: %v", err)
	}
}

func TestTagRecommendationEvidenceGroups(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("evidence-%d-", time.Now().UnixNano())
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tag WHERE name LIKE $1`, prefix+"%") })
	v := tagTestVector(1, 0)
	target := tagTestMedia(t, pool, "evidence-target", &v)
	tags := make([]string, 7)
	for i := range tags {
		tags[i] = fmt.Sprintf("%sestablished-%d", prefix, i)
	}
	oneShot := prefix + "one-shot"
	var last string
	for i := 0; i < 10; i++ {
		var embedding *pgvector.Vector
		if i < 9 {
			embedding = &v
		}
		id := tagTestMedia(t, pool, "evidence-training", embedding)
		if err := SetMediaTags(ctx, pool, id, tags); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := SetTagFeedback(ctx, pool, id, tags[0], "accept"); err != nil {
				t.Fatal(err)
			}
			if err := SetMediaTags(ctx, pool, id, append(append([]string{}, tags...), oneShot)); err != nil {
				t.Fatal(err)
			}
		}
		last = id
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	before, err := RecommendTags(ctx, pool, target)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Recommended) != 0 || len(before.LowEvidence) != 8 {
		t.Fatalf("unready embedding counted as evidence: main=%d tentative=%d", len(before.Recommended), len(before.LowEvidence))
	}
	if err := CompleteEmbedding(ctx, pool, last, "generation", DefaultEmbeddingSpace, v, "test-profile"); err != nil {
		t.Fatal(err)
	}
	opposite := tagTestVector(-1, 0)
	unrelated := tagTestMedia(t, pool, "evidence-unrelated", &opposite)
	for range 9 {
		tagTestMedia(t, pool, "evidence-contrast", &opposite)
	}
	if err := BeginClassifierRebuild(ctx, pool, time.Now().UnixNano(), "", 0); err != nil {
		t.Fatal(err)
	}
	for {
		worked, err := FitNextClassifier(ctx, pool, true)
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			break
		}
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	after, err := RecommendTags(ctx, pool, target)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Recommended) != 7 || len(after.LowEvidence) != 1 || after.LowEvidence[0].Name != oneShot || after.LowEvidence[0].Examples != 1 {
		t.Fatalf("wrong evidence groups: %+v", after)
	}
	for i, tag := range after.Recommended {
		if tag.Muted || tag.Examples != 10 || tag.Name != tags[i] {
			t.Fatalf("wrong count or tie ordering: %+v", after.Recommended)
		}
	}
	if err := SetTagFeedback(ctx, pool, target, oneShot, "reject"); err != nil {
		t.Fatal(err)
	}
	if err := SetTagFeedback(ctx, pool, target, tags[0], "accept"); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	filtered, err := RecommendTags(ctx, pool, target)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.LowEvidence) != 0 || len(filtered.Recommended) != 6 {
		t.Fatalf("groups not independently filtered: %+v", filtered)
	}
	for _, tag := range filtered.Recommended {
		if tag.Name == tags[0] || tag.Name == "tagme" {
			t.Fatalf("applied or excluded tag recommended: %s", tag.Name)
		}
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	weak, err := RecommendTags(ctx, pool, unrelated)
	if err != nil {
		t.Fatal(err)
	}
	if len(weak.Recommended) != 6 || len(weak.LowEvidence) != 0 {
		t.Fatalf("wrong muted fallback: %+v", weak)
	}
	for _, tag := range weak.Recommended {
		if !tag.Muted {
			t.Fatalf("expected muted suggestion: %+v", tag)
		}
	}

}

func TestTagRecommendationsAndNegativeFeedback(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()
	tag := fmt.Sprintf("recommend-%d", time.Now().UnixNano())
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tag WHERE name=$1`, tag) })
	v := tagTestVector(1, 0)
	a := tagTestMedia(t, pool, "recommend-a", &v)
	b := tagTestMedia(t, pool, "recommend-b", &v)
	c := tagTestMedia(t, pool, "recommend-c", &v)
	if err := SetMediaTags(ctx, pool, a, []string{tag}); err != nil {
		t.Fatal(err)
	}
	score := func(id string) float64 {
		t.Helper()
		if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
			t.Fatal(err)
		}
		result, err := RecommendTags(ctx, pool, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range append(result.Recommended, result.LowEvidence...) {
			if r.Name == "tagme" {
				t.Fatal("tagme recommendation")
			}
			if r.Name == tag {
				return r.Score
			}
		}
		return -1
	}
	before := score(c)
	if math.Abs(before-1) > 1e-6 {
		t.Fatalf("score=%f want 1", before)
	}
	if err := SetTagFeedback(ctx, pool, b, tag, "reject"); err != nil {
		t.Fatal(err)
	}
	if score(b) != -1 {
		t.Fatal("rejected tag was recommended again")
	}
	after := score(c)
	if after >= before || math.Abs(after-0.5) > 1e-6 {
		t.Fatalf("negative feedback did not lower score: %f -> %f", before, after)
	}
	if err := SetTagFeedback(ctx, pool, b, tag, "accept"); err != nil {
		t.Fatal(err)
	}
	if score(b) != -1 {
		t.Fatal("already applied tag was recommended")
	}
	if math.Abs(score(c)-before) > 1e-6 {
		t.Fatal("acceptance did not remove negative contribution")
	}
	// Rebuilds must not block in-flight writes, and edits committed after a
	// rebuild remain marked dirty so SyncDirtyTagStatistics reconciles them.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := LockMediaTx(ctx, tx, c); err != nil {
		t.Fatal(err)
	}
	err = withDirtyMediaTagsTx(ctx, tx, c, func() error {
		_, err := tx.Exec(ctx, `INSERT INTO media_negative_tag SELECT $1,id FROM tag WHERE name=$2`, c, tag)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	rebuildCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	go func() { done <- RebuildTagStatistics(rebuildCtx, pool) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rebuild blocked on pending interactive write")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var pc, nc int
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT positive_count,negative_count FROM tag_statistics s JOIN tag t ON t.id=s.tag_id WHERE t.name=$1`, tag).Scan(&pc, &nc); err != nil || pc != 2 || nc != 1 {
		t.Fatalf("rebuild lost edit: positives=%d negatives=%d err=%v", pc, nc, err)
	}
}

func TestDirtyTagStatisticsQueueSafetyAndClassifierClear(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()
	v := tagTestVector(1, 0)
	ids := make([]string, tagmodel.MinimumPositives)
	for i := range ids {
		ids[i] = tagTestMedia(t, pool, fmt.Sprintf("dirty-clear-%d", i), &v)
	}
	tag := fmt.Sprintf("clear-classifier-%d", time.Now().UnixNano())
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tag WHERE name=$1`, tag) })
	for _, id := range ids {
		if err := SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var rev, proc int64
	if err := pool.QueryRow(ctx, `SELECT revision,processed FROM tag_classifier c JOIN tag t ON t.id=c.tag_id WHERE t.name=$1 AND c.space_id=$2 AND c.profile='test-profile'`, tag, DefaultEmbeddingSpace).Scan(&rev, &proc); err != nil {
		t.Fatalf("expected classifier row once eligible: %v", err)
	}
	if proc >= rev {
		t.Fatalf("expected classifier pending fit: revision=%d processed=%d", rev, proc)
	}

	// Simulate an already-trained classifier, then drop positives below MinimumPositives.
	if _, err := pool.Exec(ctx, `UPDATE tag_classifier SET processed=revision, model_version=$3, due_at=now() WHERE tag_id=(SELECT id FROM tag WHERE name=$1) AND space_id=$2 AND profile='test-profile'`, tag, DefaultEmbeddingSpace, tagmodel.Version); err != nil {
		t.Fatal(err)
	}
	if err := SetMediaTags(ctx, pool, ids[0], nil); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var mv int
	if err := pool.QueryRow(ctx, `SELECT revision,processed,model_version FROM tag_classifier c JOIN tag t ON t.id=c.tag_id WHERE t.name=$1 AND c.space_id=$2 AND c.profile='test-profile'`, tag, DefaultEmbeddingSpace).Scan(&rev, &proc, &mv); err != nil {
		t.Fatal(err)
	}
	if proc != rev || mv != 0 {
		t.Fatalf("dropped classifier should be cleared and non-blocking: rev=%d proc=%d mv=%d", rev, proc, mv)
	}
	// A subsequent SyncDirtyTagStatistics should find nothing dirty and return 0.
	n, err := SyncDirtyTagStatistics(ctx, pool)
	if err != nil || n != 0 {
		t.Fatalf("expected empty dirty queue, got n=%d err=%v", n, err)
	}
}

func TestDirtyTagStatisticsSkipsAnOutdatedSnapshot(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()
	value := tagTestVector(1, 0)
	id := tagTestMedia(t, pool, "dirty-snapshot", &value)
	tag := fmt.Sprintf("dirty-snapshot-%d", time.Now().UnixNano())
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tag WHERE name=$1`, tag) })
	if err := SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tagStatisticsWorkerLock); err != nil {
		t.Fatal(err)
	}
	if err := computeDirtyTagBatch(ctx, tx, dirtyTagBatchSize); err != nil {
		t.Fatal(err)
	}
	var captured bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM pending_tag_statistics p JOIN tag t ON t.id=p.tag_id WHERE t.name=$1
)`, tag).Scan(&captured); err != nil || !captured {
		t.Fatalf("snapshot did not capture the tag: captured=%v err=%v", captured, err)
	}

	editCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := SetTagFeedback(editCtx, pool, id, tag, "reject"); err != nil {
		t.Fatalf("edit could not commit during statistics sync: %v", err)
	}
	if _, err := publishDirtyTagBatch(ctx, tx); err != nil {
		t.Fatal(err)
	}
	var stillDirty, published bool
	if err := tx.QueryRow(ctx, `SELECT
 EXISTS (SELECT FROM dirty_tag_statistics d WHERE d.tag_id=t.id AND d.revision=2),
 EXISTS (SELECT FROM tag_statistics s WHERE s.tag_id=t.id)
FROM tag t WHERE t.name=$1`, tag).Scan(&stillDirty, &published); err != nil || !stillDirty || published {
		t.Fatalf("stale snapshot: stillDirty=%v published=%v err=%v", stillDirty, published, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var positive, negative int64
	if err := pool.QueryRow(ctx, `SELECT positive_count, negative_count FROM tag_statistics s
JOIN tag t ON t.id=s.tag_id WHERE t.name=$1`, tag).Scan(&positive, &negative); err != nil || positive != 0 || negative != 1 {
		t.Fatalf("latest snapshot: positive=%d negative=%d err=%v", positive, negative, err)
	}
}

func TestDirtyTagStatisticsRefitsWhenExamplesChangeWithEqualSums(t *testing.T) {
	pool := tagTestPool(t)
	ctx := context.Background()
	tag := fmt.Sprintf("equal-sums-%d", time.Now().UnixNano())
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tag WHERE name=$1`, tag) })
	tagMedia := func(id string, names []string) {
		t.Helper()
		if err := SetMediaTags(ctx, pool, id, names); err != nil {
			t.Fatal(err)
		}
	}
	// Two opposite pairs cancel exactly even though they are different examples.
	x, oppositeX := tagTestVector(1, 0), tagTestVector(-1, 0)
	y, oppositeY := tagTestVector(0, 1), tagTestVector(0, -1)
	var oldPair, newPair []string
	for _, v := range []pgvector.Vector{x, oppositeX} {
		id := tagTestMedia(t, pool, "old-pair", &v)
		tagMedia(id, []string{tag})
		oldPair = append(oldPair, id)
	}
	for _, v := range []pgvector.Vector{y, oppositeY} {
		newPair = append(newPair, tagTestMedia(t, pool, "new-pair", &v))
	}
	// The small component fits in halfvec on its own, but not when added to a large sum.
	smallX := tagTestVector(0.0003, 1)
	existing := tagTestMedia(t, pool, "small-x", &smallX)
	tagMedia(existing, []string{tag})
	for range tagmodel.MinimumPositives - 3 {
		tagMedia(tagTestMedia(t, pool, "unchanged", &x), []string{tag})
	}
	state := func() (int64, string) {
		t.Helper()
		if _, err := SyncDirtyTagStatistics(ctx, pool); err != nil {
			t.Fatal(err)
		}
		var revision int64
		var sum string
		var exact bool
		if err := pool.QueryRow(ctx, `SELECT c.revision, s.positive_sum::text, s.positive_sum=(
 SELECT sum(e.value::vector(768)) FROM media_tag p JOIN media_embedding e USING (media_id)
 WHERE p.tag_id=t.id AND e.space_id=s.space_id AND e.profile=s.profile AND e.status='ready'
)
FROM tag t JOIN tag_statistics s ON s.tag_id=t.id JOIN tag_classifier c USING (tag_id, space_id, profile)
WHERE t.name=$1`, tag).Scan(&revision, &sum, &exact); err != nil || !exact {
			t.Fatalf("unexpected centroid: exact=%v err=%v", exact, err)
		}
		return revision, sum
	}
	before, beforeSum := state()
	for _, id := range oldPair {
		tagMedia(id, nil)
	}
	for _, id := range newPair {
		tagMedia(id, []string{tag})
	}
	after, afterSum := state()
	if beforeSum != afterSum || after != before+1 {
		t.Fatalf("equal centroids should still trigger a refit: sameSum=%v revision=%d->%d", beforeSum == afterSum, before, after)
	}

	tagMedia(existing, []string{tag})
	if err := SetTagFeedback(ctx, pool, existing, tag, "accept"); err != nil {
		t.Fatal(err)
	}
	var dirty bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM dirty_tag_statistics d JOIN tag t ON t.id=d.tag_id WHERE t.name=$1
)`, tag).Scan(&dirty); err != nil || dirty {
		t.Fatalf("unchanged examples queued work: dirty=%v err=%v", dirty, err)
	}
}
