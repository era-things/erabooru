package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"era/booru/internal/processing"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// CancelMissingObject turns missing-object errors into immediate River cancellations.
func CancelMissingObject(err error, key string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return river.JobCancel(fmt.Errorf("object %s missing: %w", key, err))
	}
	return err
}

// CancelPermanentMediaError marks deterministic decode and frame-preparation failures
// as permanent cancellations while letting transient probe or I/O failures retry.
func CancelPermanentMediaError(err error, operation, key string) error {
	if err == nil {
		return nil
	}
	var cancelled *river.JobCancelError
	if errors.As(err, &cancelled) {
		return err
	}
	if errors.Is(err, os.ErrNotExist) {
		return CancelMissingObject(err, key)
	}
	if errors.Is(err, processing.ErrPermanentMedia) {
		return river.JobCancel(fmt.Errorf("%s cannot be processed for %s: %w", operation, key, err))
	}
	return err
}

// RecordMediaFailure is deferred after a worker starts the current generation.
// It converts a panic before persisting the error River will receive.
func RecordMediaFailure(ctx context.Context, job *rivertype.JobRow, result *error, record func(context.Context, string, error) error) {
	if recovered := recover(); recovered != nil {
		*result = fmt.Errorf("media processing panic: %v", recovered)
	}
	if *result == nil {
		return
	}
	failureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := record(failureCtx, FailureStatus(job, *result), *result); err != nil {
		log.Printf("record job failure: %v", err)
	}
}

// HasActiveJobTx avoids requeueing application state while a finishing River
// attempt still owns its uniqueness slot. It also lets repair recover rows
// stranded by a process crash after River exhausted the job.
func HasActiveJobTx(ctx context.Context, tx pgx.Tx, args river.JobArgs) (bool, error) {
	var identity map[string]string
	switch a := args.(type) {
	case ProcessArgs:
		identity = map[string]string{"key": a.Key, "generation": a.Generation}
	case EmbedArgs:
		identity = map[string]string{"key": a.Key, "generation": a.Generation, "space": a.Space}
	case CleanupArgs:
		identity = map[string]string{"key": a.Key, "generation": a.Generation}
	default:
		panic("unsupported lifecycle job")
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return false, err
	}
	var active bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM river_job
WHERE kind=$1 AND args @> $2::jsonb
AND state IN ('available', 'pending', 'running', 'retryable', 'scheduled'))`, args.Kind(), encoded).Scan(&active)
	return active, err
}
