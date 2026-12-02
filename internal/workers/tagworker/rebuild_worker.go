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
	DB            *pgxpool.Pool
	Runner        *Runner
	ActiveProfile func() (id string, dimensions int)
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
	if dims <= 0 && job.Args.LegacyProfile != "" && w.ActiveProfile != nil {
		if id, activeDims := w.ActiveProfile(); id == job.Args.LegacyProfile {
			dims = activeDims
		}
	}
	if err := db.BeginClassifierRebuild(ctx, w.DB, job.ID, job.Args.LegacyProfile, dims); err != nil {
		return err
	}
	for {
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
		if fitted == 0 {
			break
		}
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
