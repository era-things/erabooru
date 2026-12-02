package queue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"era/booru/internal/processing"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

func TestFailureStatus(t *testing.T) {
	for _, test := range []struct {
		name    string
		attempt int
		err     error
		want    string
	}{
		{"retry", 1, errors.New("temporary"), "retrying"},
		{"exhausted", 3, errors.New("temporary"), "failed"},
		{"cancelled", 1, river.JobCancel(errors.New("unsupported")), "failed"},
		{"wrapped cancellation", 1, fmt.Errorf("processing: %w", river.JobCancel(errors.New("unsupported"))), "failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := FailureStatus(&rivertype.JobRow{Attempt: test.attempt, MaxAttempts: 3}, test.err)
			if got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestRecordMediaFailureRecoversAndRecordsUsingLiveContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var status string
	var recorded error
	work := func() (err error) {
		defer RecordMediaFailure(ctx, &rivertype.JobRow{Attempt: 1, MaxAttempts: 2}, &err, func(failureCtx context.Context, next string, cause error) error {
			if failureCtx.Err() != nil {
				t.Error("failure context should remain active after cancellation")
			}
			status, recorded = next, cause
			return nil
		})
		panic("failure")
	}
	err := work()
	if err == nil || err != recorded || err.Error() != "media processing panic: failure" || status != "retrying" {
		t.Fatalf("returned %v, recorded %v with status %q", err, recorded, status)
	}
}

func TestCancelPermanentMediaError(t *testing.T) {
	if err := CancelMissingObject(fmt.Errorf("stat: %w", os.ErrNotExist), "abc"); FailureStatus(&rivertype.JobRow{Attempt: 1, MaxAttempts: 3}, err) != "failed" {
		t.Fatalf("missing object remained retryable: %v", err)
	}
	if err := CancelPermanentMediaError(processing.PermanentMedia(errors.New("ffprobe could not decode an image frame")), "ingestion", "abc"); FailureStatus(&rivertype.JobRow{Attempt: 1, MaxAttempts: 3}, err) != "failed" {
		t.Fatalf("corrupt decode remained retryable: %v", err)
	}
	if err := CancelPermanentMediaError(errors.New("heif image requires a HEIF-capable decoder: exit status 1"), "ingestion", "abc"); FailureStatus(&rivertype.JobRow{Attempt: 1, MaxAttempts: 3}, err) != "retrying" {
		t.Fatalf("untyped message cancelled a transient error: %v", err)
	}
	if err := CancelPermanentMediaError(errors.New("exit status 1"), "ingestion", "abc"); FailureStatus(&rivertype.JobRow{Attempt: 1, MaxAttempts: 3}, err) != "retrying" {
		t.Fatalf("generic probe failure was cancelled: %v", err)
	}
}
