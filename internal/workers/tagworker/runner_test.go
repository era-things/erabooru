package tagworker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	"era/booru/internal/tagmodel"
	pgvector "github.com/pgvector/pgvector-go"
)

func TestRunnerNilSafety(t *testing.T) {
	t.Parallel()
	var r *Runner
	r.Start(context.Background())
	r.NotifySync()
	r.NotifyPool()
	r.WarmScorer(context.Background())
	r.Wait()
}

func TestRunnerEventDrivenSyncAndClassifierSchedule(t *testing.T) {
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
	defer pool.Close()

	prefix := fmt.Sprintf("runner-%d-", time.Now().UnixNano())
	tag := prefix + "tag"
	var mediaIDs []string
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag)
		if len(mediaIDs) > 0 {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media WHERE id=ANY($1)`, mediaIDs)
		}
	})

	vec := make([]float32, 64)
	vec[0] = 1
	opp := make([]float32, 64)
	opp[0] = -1
	for i := range tagmodel.MinimumPositives + 1 {
		id := fmt.Sprintf("%s%02d", prefix, i)
		mediaIDs = append(mediaIDs, id)
		v := vec
		if i == tagmodel.MinimumPositives {
			v = opp
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.InsertQueuedMedia(ctx, tx, id, "gen", "a.png", 10, time.Now()); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := db.CompleteIngestionTx(ctx, tx, db.Media{ID: id, Generation: "gen", Format: "png", Width: 10, Height: 10, Size: 10}); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := db.ImportEmbeddingTx(ctx, tx, id, "gen", pgvector.NewVector(v), "runner-profile"); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if i < tagmodel.MinimumPositives {
			if err := db.SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Start runner without calling NotifySync first: startup catch-up must sync the
	// durable dirty rows and schedule classifier fitting cleanly.
	runnerCtx, stopRunner := context.WithCancel(ctx)
	runner := NewRunner(pool, WithSyncDelay(25*time.Millisecond))
	runner.Start(runnerCtx)
	defer func() {
		stopRunner()
		runner.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		var count int64
		err := pool.QueryRow(ctx, `SELECT positive_count FROM tag_statistics s JOIN tag t ON t.id=s.tag_id WHERE t.name=$1 AND s.profile='runner-profile'`, tag).Scan(&count)
		if err == nil && count == tagmodel.MinimumPositives {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("startup catch-up did not sync statistics (err=%v, count=%d)", err, count)
		}
		time.Sleep(25 * time.Millisecond)
	}

	nextAt, err := db.NextClassifierWorkAt(ctx, pool)
	if err != nil || nextAt == nil {
		t.Fatalf("expected scheduled classifier due time, got nextAt=%v err=%v", nextAt, err)
	}

	// Force classifier due immediately, notify runner, and verify it trains without polling.
	if _, err := pool.Exec(ctx, `UPDATE tag_classifier SET due_at=now()-interval '1 second' WHERE tag_id=(SELECT id FROM tag WHERE name=$1)`, tag); err != nil {
		t.Fatal(err)
	}
	runner.NotifyPool()

	deadline = time.Now().Add(5 * time.Second)
	for {
		var processed, revision int64
		err := pool.QueryRow(ctx, `SELECT processed, revision FROM tag_classifier c JOIN tag t ON t.id=c.tag_id WHERE t.name=$1 AND c.profile='runner-profile'`, tag).Scan(&processed, &revision)
		if err == nil && processed == revision {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("event-driven fit did not complete: processed=%d revision=%d err=%v", processed, revision, err)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Subsequent NotifySync propagates an incremental edit.
	if err := db.SetTagFeedback(ctx, pool, mediaIDs[0], tag, "reject"); err != nil {
		t.Fatal(err)
	}
	runner.NotifySync()

	deadline = time.Now().Add(5 * time.Second)
	for {
		var pos, neg int64
		err := pool.QueryRow(ctx, `SELECT positive_count, negative_count FROM tag_statistics s JOIN tag t ON t.id=s.tag_id WHERE t.name=$1 AND s.profile='runner-profile'`, tag).Scan(&pos, &neg)
		if err == nil && pos == tagmodel.MinimumPositives-1 && neg == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("NotifySync did not sync incremental edit: pos=%d neg=%d err=%v", pos, neg, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestRunnerRetriesLockedDirtyRowsAfterRollback(t *testing.T) {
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
	defer pool.Close()

	prefix := fmt.Sprintf("locked-dirty-%d-", time.Now().UnixNano())
	tag := prefix + "tag"
	id := prefix + "media"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media WHERE id=$1`, id)
	})

	vec := make([]float32, 64)
	vec[0] = 1
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertQueuedMedia(ctx, tx, id, "gen", "a.png", 10, time.Now()); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := db.CompleteIngestionTx(ctx, tx, db.Media{ID: id, Generation: "gen", Format: "png", Width: 10, Height: 10, Size: 10}); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := db.ImportEmbeddingTx(ctx, tx, id, "gen", pgvector.NewVector(vec), "locked-profile"); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
		t.Fatal(err)
	}

	// Simulate an uncommitted writer locking the existing dirty_tag_statistics row
	// while the sync worker runs, then rolling back without notifying again.
	lockerTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockerTx.Rollback(context.Background())
	if _, err := lockerTx.Exec(ctx, `UPDATE dirty_tag_statistics SET revision=revision+1 WHERE tag_id=(SELECT id FROM tag WHERE name=$1)`, tag); err != nil {
		t.Fatal(err)
	}

	runnerCtx, stopRunner := context.WithCancel(ctx)
	runner := NewRunner(pool, WithSyncDelay(25*time.Millisecond), WithContentionDelay(50*time.Millisecond))
	runner.Start(runnerCtx)
	defer func() {
		stopRunner()
		runner.Wait()
	}()

	// Give the startup sync pass time to run and hit SKIP LOCKED (synced=0).
	time.Sleep(150 * time.Millisecond)
	if err := lockerTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// Without calling NotifySync, the runner must pick up the remaining dirty row.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var count int64
		err := pool.QueryRow(ctx, `SELECT positive_count FROM tag_statistics s JOIN tag t ON t.id=s.tag_id WHERE t.name=$1 AND s.profile='locked-profile'`, tag).Scan(&count)
		if err == nil && count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dirty row remained stuck after lock holder rolled back: count=%d err=%v", count, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestRunnerBacksOffOnClassifierLockContention(t *testing.T) {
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
	defer pool.Close()

	prefix := fmt.Sprintf("busy-fit-%d-", time.Now().UnixNano())
	tag := prefix + "tag"
	var mediaIDs []string
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag)
		if len(mediaIDs) > 0 {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media WHERE id=ANY($1)`, mediaIDs)
		}
	})

	vec := make([]float32, 64)
	vec[0] = 1
	opp := make([]float32, 64)
	opp[0] = -1
	for i := range tagmodel.MinimumPositives + 1 {
		id := fmt.Sprintf("%s%02d", prefix, i)
		mediaIDs = append(mediaIDs, id)
		v := vec
		if i == tagmodel.MinimumPositives {
			v = opp
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.InsertQueuedMedia(ctx, tx, id, "gen", "a.png", 10, time.Now()); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := db.CompleteIngestionTx(ctx, tx, db.Media{ID: id, Generation: "gen", Format: "png", Width: 10, Height: 10, Size: 10}); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := db.ImportEmbeddingTx(ctx, tx, id, "gen", pgvector.NewVector(v), "busy-profile"); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if i < tagmodel.MinimumPositives {
			if err := db.SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.SyncDirtyTagStatistics(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tag_classifier SET due_at=now()-interval '1 second' WHERE tag_id=(SELECT id FROM tag WHERE name=$1)`, tag); err != nil {
		t.Fatal(err)
	}

	// Hold the classifier advisory lock (simulating RebuildWorker).
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, db.ClassifierLeaseLock); err != nil {
		t.Fatal(err)
	}
	unlocked := false
	defer func() {
		if !unlocked {
			_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, db.ClassifierLeaseLock)
		}
	}()

	if worked, err := db.FitNextClassifier(ctx, pool, false); worked || !errors.Is(err, db.ErrClassifierBusy) {
		t.Fatalf("expected ErrClassifierBusy while lease held, got worked=%v err=%v", worked, err)
	}

	// Start runner while lease is held and verify it backs off without crashing or fitting,
	// then completes once the lease is released.
	runnerCtx, stopRunner := context.WithCancel(ctx)
	runner := NewRunner(pool, WithSyncDelay(25*time.Millisecond), WithContentionDelay(75*time.Millisecond))
	runner.Start(runnerCtx)
	defer func() {
		stopRunner()
		runner.Wait()
	}()

	time.Sleep(150 * time.Millisecond)
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, db.ClassifierLeaseLock); err != nil {
		t.Fatal(err)
	}
	unlocked = true

	deadline := time.Now().Add(5 * time.Second)
	for {
		var processed, revision int64
		err := pool.QueryRow(ctx, `SELECT processed, revision FROM tag_classifier c JOIN tag t ON t.id=c.tag_id WHERE t.name=$1 AND c.profile='busy-profile'`, tag).Scan(&processed, &revision)
		if err == nil && processed == revision {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("classifier fit did not recover after contention backoff: processed=%d revision=%d err=%v", processed, revision, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestRunnerWarmsTagScorerOnSync(t *testing.T) {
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

	prefix := fmt.Sprintf("warm-%d-", time.Now().UnixNano())
	tag := prefix + "tag"
	id := prefix + "a"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tag WHERE name=$1`, tag)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media WHERE id=$1`, id)
	})

	vec := make([]float32, 32)
	vec[0] = 1
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertQueuedMedia(ctx, tx, id, "gen", "warm.png", 10, time.Now()); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := db.CompleteIngestionTx(ctx, tx, db.Media{ID: id, Generation: "gen", Format: "png", Width: 10, Height: 10, Size: 10}); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := db.ImportEmbeddingTx(ctx, tx, id, "gen", pgvector.NewVector(vec), "warm-profile"); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMediaTags(ctx, pool, id, []string{tag}); err != nil {
		t.Fatal(err)
	}

	scorer := db.NewTagScorer(pool)
	runnerCtx, stopRunner := context.WithCancel(ctx)
	runner := NewRunner(pool, WithSyncDelay(25*time.Millisecond), WithScorer(scorer, func() []string { return []string{"warm-profile"} }))
	runner.Start(runnerCtx)
	defer func() {
		stopRunner()
		runner.Wait()
	}()

	runner.NotifySync()
	deadline := time.Now().Add(5 * time.Second)
	for scorer.Revision() < 0 {
		if time.Now().After(deadline) {
			t.Fatalf("runner did not warm TagScorer after sync (revision=%d)", scorer.Revision())
		}
		time.Sleep(25 * time.Millisecond)
	}
	recs, err := scorer.RecommendTags(ctx, id)
	if err != nil || !recs.EmbeddingReady {
		t.Fatalf("expected warmed scorer to evaluate media cleanly: recs=%+v err=%v", recs, err)
	}
}
