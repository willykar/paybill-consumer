// Package worker runs a fixed pool of goroutines that drain the payment queue, plus the outbox sender.
package worker

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/willykar/paybill-consumer/internal/store"
)

// Processor is the part of the store the pool needs (an interface so tests can fake it).
type Processor interface {
	ProcessNext(ctx context.Context) (store.Result, bool, error)
	RecordFailure(ctx context.Context, jobID int64, cause error, maxAttempts int) error
}

type Pool struct {
	DB           Processor
	Workers      int
	PollInterval time.Duration // fallback wake-up if a notification is missed
	MaxAttempts  int
	Wake         <-chan struct{}
	Log          *slog.Logger
}

// Run starts the workers and blocks until ctx is cancelled and every in-flight transaction has finished.
func (p Pool) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < p.Workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			p.loop(ctx, p.Log.With("worker", n))
		}(i)
	}
	wg.Wait()
}

// loop: drain everything pending, then sleep until notified or the fallback timer fires.
func (p Pool) loop(ctx context.Context, log *slog.Logger) {
	t := time.NewTicker(p.PollInterval)
	defer t.Stop()
	for {
		p.drain(ctx, log)
		select {
		case <-ctx.Done():
			return
		case <-p.Wake:
		case <-t.C:
		}
	}
}

func (p Pool) drain(ctx context.Context, log *slog.Logger) {
	for ctx.Err() == nil {
		// A fresh context per job: on shutdown the job already in flight still commits.
		jobCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		res, found, err := p.DB.ProcessNext(jobCtx)
		if err != nil {
			log.Error("payment job failed", "job_id", res.JobID, "tx_id", res.TxID, "err", err)
			if res.JobID != 0 {
				if ferr := p.DB.RecordFailure(jobCtx, res.JobID, err, p.MaxAttempts); ferr != nil {
					log.Error("could not record failure", "job_id", res.JobID, "err", ferr)
				}
			}
			cancel()
			return // back off until the next wake-up
		}
		cancel()
		if !found {
			return
		}
		log.Info("payment processed", "tx_id", res.TxID, "outcome", res.Outcome, "reference", res.Reference,
			"status", res.Status, "overpaid_cents", res.Overpaid)
	}
}

// OutboxSender delivers queued side effects. Send returns the final status ("sent" or "skipped").
type OutboxSender struct {
	DB interface {
		ClaimOutbox(ctx context.Context, maxAttempts int, send func(store.OutboxItem) (string, error)) (bool, error)
	}
	Send        func(store.OutboxItem) (string, error)
	Every       time.Duration
	MaxAttempts int
	Log         *slog.Logger
}

func (o OutboxSender) Run(ctx context.Context) {
	t := time.NewTicker(o.Every)
	defer t.Stop()
	for {
		for ctx.Err() == nil {
			found, err := o.DB.ClaimOutbox(ctx, o.MaxAttempts, o.Send)
			if err != nil {
				o.Log.Error("outbox", "err", err)
				break
			}
			if !found {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
