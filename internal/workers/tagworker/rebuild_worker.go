package tagworker

import (
	"context"
	"errors"
	"time"

	"era/booru/internal/db"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"era/booru/internal/queue"
)

type RebuildWorker struct {
	river.WorkerDefaults[queue.RebuildTagStatisticsArgs]
	DB     *pgxpool.Pool
	Runner *Runner
}

func fitBatch(ctx context.Context, pool *pgxpool.Pool, rebuild bool) error {
	for range 16 {
		worked, err := db.FitNextClassifier(ctx, pool, rebuild)
		if err != nil || !worked {
			return err
		}
	}
	return nil
}

func (*RebuildWorker) Timeout(*river.Job[queue.RebuildTagStatisticsArgs]) time.Duration {
	return 15 * time.Minute
}

func (w *RebuildWorker) Work(ctx context.Context, job *river.Job[queue.RebuildTagStatisticsArgs]) error {
	if err := db.BeginClassifierRebuild(ctx, w.DB, job.ID, job.Args.LegacyProfile); err != nil {
		return err
	}
	if err := fitBatch(ctx, w.DB, true); err != nil {
		if errors.Is(err, db.ErrClassifierBusy) {
			return river.JobSnooze(time.Second)
		}
		return err
	}
	done, err := db.FinishClassifierRebuild(ctx, w.DB, job.ID)
	if err != nil {
		return err
	}
	if done {
		w.Runner.NotifySync()
		return nil
	}
	return river.JobSnooze(time.Second)
}
