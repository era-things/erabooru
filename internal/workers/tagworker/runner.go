package tagworker

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"era/booru/internal/db"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultSyncDelay       = 3 * time.Second
	defaultContentionDelay = 1 * time.Second
	defaultRetryDelay      = 10 * time.Second
)

// Notifier wakes background tag statistics and classifier maintenance on edits.
type Notifier interface {
	NotifySync()
	NotifyPool()
}

// Runner executes coalesced dirty tag statistics sync and classifier fitting
// without periodic database polling when idle.
type Runner struct {
	pool            *pgxpool.Pool
	syncDelay       time.Duration
	contentionDelay time.Duration
	syncCh          chan struct{}
	fitCh           chan struct{}
	wg              sync.WaitGroup
}

type RunnerOption func(*Runner)

func WithSyncDelay(delay time.Duration) RunnerOption {
	return func(r *Runner) {
		if delay >= 0 {
			r.syncDelay = delay
		}
	}
}

func WithContentionDelay(delay time.Duration) RunnerOption {
	return func(r *Runner) {
		if delay >= 0 {
			r.contentionDelay = delay
		}
	}
}

func NewRunner(pool *pgxpool.Pool, opts ...RunnerOption) *Runner {
	r := &Runner{
		pool:            pool,
		syncDelay:       defaultSyncDelay,
		contentionDelay: defaultContentionDelay,
		syncCh:          make(chan struct{}, 1),
		fitCh:           make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func (r *Runner) Start(ctx context.Context) {
	if r == nil {
		return
	}
	r.wg.Add(2)
	go r.runSync(ctx)
	go r.runFit(ctx)
}

func (r *Runner) Wait() {
	if r == nil {
		return
	}
	r.wg.Wait()
}

func (r *Runner) NotifySync() {
	if r == nil {
		return
	}
	select {
	case r.syncCh <- struct{}{}:
	default:
	}
}

func (r *Runner) NotifyPool() {
	if r == nil {
		return
	}
	r.notifyFit()
}

func (r *Runner) notifyFit() {
	select {
	case r.fitCh <- struct{}{}:
	default:
	}
}

func (r *Runner) runSync(ctx context.Context) {
	defer r.wg.Done()
	delay := time.Duration(0)
	// Run an initial catch-up pass on startup for durable dirty markers.
	immediate := true
	for {
		if !immediate {
			if delay > 0 {
				if !sleepCtx(ctx, nil, delay) {
					return
				}
			} else {
				select {
				case <-ctx.Done():
					return
				case <-r.syncCh:
				}
				if r.syncDelay > 0 && !sleepCtx(ctx, nil, r.syncDelay) {
					return
				}
			}
		}
		immediate = false
		delay = 0
		select {
		case <-r.syncCh:
		default:
		}
		synced, err := db.SyncDirtyTagStatistics(ctx, r.pool)
		if synced > 0 {
			r.notifyFit()
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("sync tag statistics: %v", err)
			delay = defaultRetryDelay
			continue
		}
		remaining, err := db.HasDirtyTagStatistics(ctx, r.pool)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("check dirty tag statistics: %v", err)
			delay = defaultRetryDelay
			continue
		}
		if remaining {
			delay = r.contentionDelay
		}
	}
}

func (r *Runner) runFit(ctx context.Context) {
	defer r.wg.Done()
	for {
		select {
		case <-r.fitCh:
		default:
		}
		if err := db.RefreshClassifierPool(ctx, r.pool); err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("refresh classifier pool: %v", err)
			if !sleepCtx(ctx, r.fitCh, defaultRetryDelay) {
				return
			}
			continue
		}
		if err := fitBatch(ctx, r.pool, false); err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, db.ErrClassifierBusy) {
				// Avoid waking early on continuous edits while another worker holds the lease.
				if !sleepCtx(ctx, nil, r.contentionDelay) {
					return
				}
				continue
			}
			log.Printf("fit tag classifiers: %v", err)
			if !sleepCtx(ctx, r.fitCh, defaultRetryDelay) {
				return
			}
			continue
		}
		nextAt, err := db.NextClassifierWorkAt(ctx, r.pool)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("check next classifier work: %v", err)
			if !sleepCtx(ctx, r.fitCh, defaultRetryDelay) {
				return
			}
			continue
		}
		if nextAt == nil {
			select {
			case <-ctx.Done():
				return
			case <-r.fitCh:
			}
			continue
		}
		if wait := time.Until(*nextAt); wait > 0 {
			if !sleepCtx(ctx, r.fitCh, wait) {
				return
			}
		}
	}
}

func sleepCtx(ctx context.Context, wake <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}
