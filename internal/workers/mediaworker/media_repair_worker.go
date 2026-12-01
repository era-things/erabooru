package mediaworker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"era/booru/internal/db"
	embed "era/booru/internal/embeddings"
	"era/booru/internal/queue"
	"era/booru/internal/storage"
	"era/booru/internal/workers/tagworker"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

type RepairWorker struct {
	river.WorkerDefaults[queue.RepairMediaArgs]
	Store   *storage.Store
	DB      *pgxpool.Pool
	TagSync tagworker.Notifier
}

type RepairResult struct {
	Processing int `json:"processing_jobs"`
	Embedding  int `json:"embedding_jobs"`
	Cleanup    int `json:"cleanup_jobs"`
}

func (*RepairWorker) Timeout(*river.Job[queue.RepairMediaArgs]) time.Duration {
	return 30 * time.Minute
}

func (w *RepairWorker) Work(ctx context.Context, _ *river.Job[queue.RepairMediaArgs]) error {
	if err := w.Store.SweepIncoming(ctx, storage.DefaultIncomingMaxAge); err != nil {
		return fmt.Errorf("sweep staging: %w", err)
	}
	tracked, candidates, err := w.repairCandidates(ctx)
	if err != nil {
		return err
	}
	err = w.Store.WalkOriginals(ctx, func(id string) error {
		if !storage.ValidMediaID(id) {
			return nil
		}
		if needsRepair, exists := tracked[id]; !exists || needsRepair {
			candidates = append(candidates, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.Sort(candidates)
	client := river.ClientFromContext[pgx.Tx](ctx)
	var result RepairResult
	for ids := range slices.Chunk(slices.Compact(candidates), 250) {
		jobs, err := w.repairChunk(ctx, client, ids)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			switch job.(type) {
			case queue.ProcessArgs:
				result.Processing++
			case queue.EmbedArgs:
				result.Embedding++
			case queue.CleanupArgs:
				result.Cleanup++
			}
		}
	}
	if result.Embedding > 0 && w.TagSync != nil {
		w.TagSync.NotifySync()
	}
	return river.RecordOutput(ctx, result)
}

// The snapshot filters out healthy media and in-flight work. The worker
// rechecks candidates under the same media lock as publication and cleanup.
func (w *RepairWorker) repairCandidates(ctx context.Context) (map[string]bool, []string, error) {
	rows, err := w.DB.Query(ctx, `
WITH active AS MATERIALIZED (
 SELECT DISTINCT kind, args->>'key' AS id, args->>'generation' AS generation, args->>'space' AS space
 FROM river_job WHERE kind IN ('process_media', 'embed_media', 'cleanup_media')
 AND state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
)
SELECT m.id, false, CASE WHEN m.status = 'ready' THEN
 $1 AND j.id IS NULL AND (e.status IS DISTINCT FROM 'ready' OR e.generation IS DISTINCT FROM m.generation)
 ELSE j.id IS NULL END
FROM media m
LEFT JOIN media_embedding e ON e.media_id=m.id AND e.space_id=$2
LEFT JOIN active j ON j.id=m.id AND j.generation=m.generation AND (
 (m.status='ready' AND j.kind='embed_media' AND j.space=$2) OR
 (m.status<>'ready' AND j.kind='process_media')
)
UNION ALL
SELECT d.id, true, d.cleaned_at IS NULL AND j.id IS NULL
FROM deleted_media d LEFT JOIN active j
 ON j.kind='cleanup_media' AND j.id=d.id AND j.generation=d.generation
`, embed.Available(), db.DefaultEmbeddingSpace)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	tracked := make(map[string]bool)
	var cleanup []string
	for rows.Next() {
		var id string
		var deleted, needsRepair bool
		if err := rows.Scan(&id, &deleted, &needsRepair); err != nil {
			return nil, nil, err
		}
		tracked[id] = needsRepair && !deleted
		if deleted && needsRepair {
			cleanup = append(cleanup, id)
		}
	}
	return tracked, cleanup, rows.Err()
}

func (w *RepairWorker) repairChunk(ctx context.Context, client *river.Client[pgx.Tx], ids []string) ([]river.JobArgs, error) {
	tx, err := w.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := db.LockMediaBatchTx(ctx, tx, ids); err != nil {
		return nil, err
	}
	jobs := make([]river.JobArgs, 0, len(ids))
	for _, id := range ids {
		job, err := w.repairMedia(ctx, tx, id)
		if err != nil {
			return nil, fmt.Errorf("repair %s: %w", id, err)
		}
		if job != nil {
			jobs = append(jobs, job)
		}
	}
	if err := queue.EnqueueManyTx(ctx, client, tx, jobs); err != nil {
		return nil, err
	}
	return jobs, tx.Commit(ctx)
}

func (w *RepairWorker) repairMedia(ctx context.Context, tx pgx.Tx, id string) (river.JobArgs, error) {
	var generation string
	var pending bool
	err := tx.QueryRow(ctx, `SELECT generation, cleaned_at IS NULL FROM deleted_media WHERE id=$1`, id).Scan(&generation, &pending)
	if err == nil {
		if !pending {
			return nil, nil
		}
		job := queue.CleanupArgs{Key: id, Generation: generation}
		if active, err := queue.HasActiveJobTx(ctx, tx, job); active || err != nil {
			return nil, err
		}
		return job, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	generation, status, err := db.MediaLifecycle(ctx, tx, id)
	orphan := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !orphan {
		return nil, err
	}
	if status == "ready" {
		if !embed.Available() {
			return nil, nil
		}
		job := queue.EmbedArgs{Key: id, Generation: generation, Space: db.DefaultEmbeddingSpace}
		if active, err := queue.HasActiveJobTx(ctx, tx, job); active || err != nil {
			return nil, err
		}
		info, err := os.Stat(w.Store.OriginalPath(id))
		if os.IsNotExist(err) || (err == nil && !info.Mode().IsRegular()) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if queued, err := db.QueueEmbeddingTx(ctx, tx, id, generation, job.Space); !queued || err != nil {
			return nil, err
		}
		return job, nil
	}

	job := queue.ProcessArgs{Key: id, Generation: generation}
	if !orphan {
		if active, err := queue.HasActiveJobTx(ctx, tx, job); active || err != nil {
			return nil, err
		}
	}
	info, err := os.Stat(w.Store.OriginalPath(id))
	if os.IsNotExist(err) || (err == nil && !info.Mode().IsRegular()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if orphan {
		job.Generation, err = db.NewMediaGeneration()
		if err != nil {
			return nil, err
		}
		_, err = db.InsertQueuedMedia(ctx, tx, id, job.Generation, "", info.Size(), time.Now().UTC())
	} else {
		err = db.RequeueIngestionTx(ctx, tx, id, generation)
	}
	if err != nil {
		return nil, err
	}
	return job, nil
}
