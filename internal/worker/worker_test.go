package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/willykar/paybill-consumer/internal/store"
)

type fakeDB struct {
	mu       sync.Mutex
	pending  int
	failNext bool
	failures []int64
	done     int
}

func (f *fakeDB) ProcessNext(context.Context) (store.Result, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		return store.Result{JobID: 7}, true, errors.New("db hiccup")
	}
	if f.pending == 0 {
		return store.Result{}, false, nil
	}
	f.pending--
	f.done++
	return store.Result{JobID: int64(f.done), Outcome: "done"}, true, nil
}

func (f *fakeDB) RecordFailure(_ context.Context, id int64, _ error, _ int) error {
	f.mu.Lock()
	f.failures = append(f.failures, id)
	f.mu.Unlock()
	return nil
}

func run(t *testing.T, db *fakeDB, wake chan struct{}, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	Pool{DB: db, Workers: 3, PollInterval: 20 * time.Millisecond, MaxAttempts: 5, Wake: wake,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}.Run(ctx)
}

func TestPoolDrainsEverything(t *testing.T) {
	db := &fakeDB{pending: 50}
	run(t, db, make(chan struct{}, 1), 300*time.Millisecond)
	if db.done != 50 || db.pending != 0 {
		t.Fatalf("done=%d pending=%d", db.done, db.pending)
	}
}

func TestFailureIsRecordedAndPoolKeepsGoing(t *testing.T) {
	db := &fakeDB{pending: 3, failNext: true}
	run(t, db, make(chan struct{}, 1), 300*time.Millisecond)
	if len(db.failures) != 1 || db.failures[0] != 7 {
		t.Fatalf("failures=%v, want [7]", db.failures)
	}
	if db.done != 3 {
		t.Fatalf("done=%d: the pool must recover after a failure", db.done)
	}
}

func TestRunReturnsOnCancel(t *testing.T) {
	finished := make(chan struct{})
	go func() { run(t, &fakeDB{}, make(chan struct{}, 1), 50*time.Millisecond); close(finished) }()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("pool did not stop after cancel")
	}
}
