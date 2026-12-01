package queue

import (
	"context"
	"era/booru/internal/processing"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
)

var activeUniqueStates = []rivertype.JobState{
	rivertype.JobStateAvailable,
	rivertype.JobStatePending,
	rivertype.JobStateRunning,
	rivertype.JobStateRetryable,
	rivertype.JobStateScheduled,
}

// NewClient creates a River client using the provided database pool and workers.
func NewClient(ctx context.Context, pool *pgxpool.Pool, workers *river.Workers, ingestConcurrency, embedConcurrency int) (*river.Client[pgx.Tx], error) {
	migrator, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return nil, err
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return nil, err
	}
	return river.NewClient(riverpgxv5.New(pool), (&river.Config{
		Queues: map[string]river.QueueConfig{
			"process":     {MaxWorkers: ingestConcurrency},
			"embed":       {MaxWorkers: embedConcurrency},
			"tag_stats":   {MaxWorkers: 1},
			"maintenance": {MaxWorkers: 1},
		},
		Workers: workers,
		PeriodicJobs: []*river.PeriodicJob{
			river.NewPeriodicJob(river.PeriodicInterval(3*time.Second), func() (river.JobArgs, *river.InsertOpts) { return SyncTagStatsArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}),
			river.NewPeriodicJob(river.PeriodicInterval(10*time.Second), func() (river.JobArgs, *river.InsertOpts) { return FitTagsArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}),
		},
	}).WithDefaults())
}

// Enqueue inserts a job into the default queue.
func Enqueue(ctx context.Context, c *river.Client[pgx.Tx], args river.JobArgs) error {
	return EnqueueTx(ctx, c, nil, args)
}

func EnqueueTx(ctx context.Context, c *river.Client[pgx.Tx], tx pgx.Tx, args river.JobArgs) error {
	opts := insertOverrides(args)
	var err error
	if tx == nil {
		_, err = c.Insert(ctx, args, opts)
	} else {
		_, err = c.InsertTx(ctx, tx, args, opts)
	}
	return err
}

func EnqueueManyTx(ctx context.Context, c *river.Client[pgx.Tx], tx pgx.Tx, args []river.JobArgs) error {
	if len(args) == 0 {
		return nil
	}
	params := make([]river.InsertManyParams, 0, len(args))
	for _, job := range args {
		params = append(params, river.InsertManyParams{Args: job, InsertOpts: insertOverrides(job)})
	}
	_, err := c.InsertManyTx(ctx, tx, params)
	return err
}

func insertOverrides(args river.JobArgs) *river.InsertOpts {
	switch args.(type) {
	case ProcessArgs, CleanupArgs:
		return &river.InsertOpts{Queue: "process"}
	case EmbedArgs:
		return &river.InsertOpts{Queue: "embed", Priority: 2}
	}
	return nil
}

type RepairMediaArgs struct{}

func (RepairMediaArgs) Kind() string { return "repair_media" }
func (RepairMediaArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "maintenance", MaxAttempts: 3, UniqueOpts: river.UniqueOpts{ByState: activeUniqueStates}}
}

type SyncTagStatsArgs struct{}

func (SyncTagStatsArgs) Kind() string { return "sync_tag_statistics" }
func (SyncTagStatsArgs) InsertOpts() river.InsertOpts {
	// The next tick retries any work that remains in the dirty table.
	return river.InsertOpts{Queue: "tag_stats", MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByState: activeUniqueStates}}
}

type FitTagsArgs struct{}

func (FitTagsArgs) Kind() string { return "fit_tag_classifiers" }
func (FitTagsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "maintenance", MaxAttempts: 3, UniqueOpts: river.UniqueOpts{ByState: activeUniqueStates}}
}

type RebuildTagStatisticsArgs struct {
	LegacyProfile string `json:"legacy_profile,omitempty"`
}

func (RebuildTagStatisticsArgs) Kind() string { return "rebuild_tag_statistics" }
func (RebuildTagStatisticsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "maintenance", MaxAttempts: 3, UniqueOpts: river.UniqueOpts{ByState: activeUniqueStates}}
}

func WorkerEnqueue(ctx context.Context, args river.JobArgs) error {
	client := river.ClientFromContext[pgx.Tx](ctx)
	if client == nil {
		return river.ErrNotFound
	}
	return Enqueue(ctx, client, args)
}

type ProcessArgs struct {
	Key         string `json:"key"`
	Generation  string `json:"generation"`
	ContentType string `json:"content_type,omitempty"`
}

func (ProcessArgs) Kind() string { return "process_media" }

func (ProcessArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 3, UniqueOpts: river.UniqueOpts{
		ByArgs:  true,
		ByState: activeUniqueStates,
	}}
}

type EmbedArgs struct {
	Key        string                  `json:"key" river:"unique"`
	Generation string                  `json:"generation" river:"unique"`
	Space      string                  `json:"space" river:"unique"`
	Timings    processing.MediaTimings `json:"timings"`
}

func (EmbedArgs) Kind() string { return "embed_media" }

func (EmbedArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 3, UniqueOpts: river.UniqueOpts{
		ByArgs:  true,
		ByState: activeUniqueStates,
	}}
}

// FailureStatus describes the durable job's next action, not just this attempt.
func FailureStatus(job *rivertype.JobRow, err error) string {
	var cancelled *river.JobCancelError
	if errors.As(err, &cancelled) || job.Attempt >= job.MaxAttempts {
		return "failed"
	}
	return "retrying"
}

type CleanupArgs struct {
	Key        string `json:"key"`
	Generation string `json:"generation"`
}

func (CleanupArgs) Kind() string { return "cleanup_media" }
func (CleanupArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 25, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: activeUniqueStates}}
}
