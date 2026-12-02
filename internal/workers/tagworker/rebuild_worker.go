package tagworker

import (
	"context"
	"errors"
	"time"

	"era/booru/internal/db"
	embed "era/booru/internal/embeddings"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"era/booru/internal/queue"
)

type RebuildWorker struct {
	river.WorkerDefaults[queue.RebuildTagStatisticsArgs]
	DB     *pgxpool.Pool
	Runner *Runner
}

func fitBatch(ctx context.Context, pool *pgxpool.Pool, rebuild bool) (int, error) {
	fitted := 0
	for range 16 {
		worked, err := db.FitNextClassifier(ctx, pool, rebuild)
		if worked {
			fitted++
		}
		if err != nil || !worked {
			return fitted, err
		}
	}
	return fitted, nil
}

func (*RebuildWorker) Timeout(*river.Job[queue.RebuildTagStatisticsArgs]) time.Duration {
	return 15 * time.Minute
}

func (w *RebuildWorker) Work(ctx context.Context, job *river.Job[queue.RebuildTagStatisticsArgs]) error {
	dims := job.Args.LegacyDimensions
	if dims <= 0 && job.Args.LegacyProfile != "" {
		if active := embed.ActiveProfile(); active.ID == job.Args.LegacyProfile {
			dims = active.Dimensions
		}
	}
	if err := db.BeginClassifierRebuild(ctx, w.DB, job.ID, job.Args.LegacyProfile, dims); err != nil {
		return err
	}
	fitted, err := fitBatch(ctx, w.DB, true)
	if fitted > 0 && w.Runner != nil {
		w.Runner.WarmScorer(ctx)
	}
	if err != nil {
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
		if w.Runner != nil {
			w.Runner.WarmScorer(ctx)
			w.Runner.NotifySync()
		}
		return nil
	}
	return river.JobSnooze(time.Second)
}
