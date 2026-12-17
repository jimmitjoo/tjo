package jobs

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// A job that takes longer than LockTimeout must still run once.
//
// The claim lasted LockTimeout from the moment it was made and nothing
// extended it, while a handler may run for thirty minutes against a timeout of
// five. Every other worker's next poll after the timeout took the job again:
// with the timeout at one second and a 3.5 s handler, three copies ran at
// once.
func TestAJobLongerThanItsLeaseRunsOnce(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		q.LockTimeout = 300 * time.Millisecond

		var runs, running, peak atomic.Int32

		proc := NewJobProcessor(DefaultRetryConfig())
		proc.RegisterHandlerFunc("slow", func(ctx context.Context, job *Job) error {
			runs.Add(1)
			if n := running.Add(1); n > peak.Load() {
				peak.Store(n)
			}
			defer running.Add(-1)

			// Five lock timeouts, and several polls by the idle workers.
			select {
			case <-time.After(1500 * time.Millisecond):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})

		job := NewJob("slow", "default", nil)
		job.MaxAttempts = 10
		if err := q.Push(job); err != nil {
			t.Fatal(err)
		}

		for i := 0; i < 4; i++ {
			w := NewWorker("lease-test", q, proc)
			w.Start()
			defer w.Stop()
		}

		waitFor(t, "the job to complete", func() bool {
			return q.CountByStatus(JobStatusCompleted) == 1
		})

		if got := runs.Load(); got != 1 {
			t.Errorf("the handler ran %d times (%d at once), want once", got, peak.Load())
		}
		if _, attempts, _ := lockOf(t, q, job.ID); attempts != 1 {
			t.Errorf("attempts = %d, want 1", attempts)
		}
	})
}

// When the claim is gone the handler is told, through its context, and what it
// then reports is not written.
func TestAHandlerIsCancelledWhenItsClaimIsLost(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		q.LockTimeout = 300 * time.Millisecond

		started := make(chan struct{})
		cause := make(chan error, 1)

		proc := NewJobProcessor(DefaultRetryConfig())
		proc.RegisterHandlerFunc("held", func(ctx context.Context, job *Job) error {
			close(started)
			select {
			case <-ctx.Done():
				cause <- context.Cause(ctx)
				return ctx.Err()
			case <-time.After(10 * time.Second):
				cause <- nil
				return nil
			}
		})

		job := NewJob("held", "default", nil)
		if err := q.Push(job); err != nil {
			t.Fatal(err)
		}

		w := NewWorker("lease-test", q, proc)
		w.Start()
		defer w.Stop()
		<-started

		// Another worker has the job now, as after a claim that expired.
		if _, err := q.db.Exec(q.rebind(
			`UPDATE tjo_jobs SET locked_by = 'someone-else', locked_at = ? WHERE id = ?`),
			time.Now().UTC().Add(time.Hour), job.ID); err != nil {
			t.Fatal(err)
		}

		select {
		case err := <-cause:
			if !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("the handler's context ended with cause %v, want ErrLeaseLost", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the handler was still running 5 s after its claim was taken")
		}

		// The handler returned an error. It is not this worker's job to fail.
		waitFor(t, "the worker to go idle", func() bool { return w.GetStatus() == WorkerStatusIdle })
		status, attempts, lockedBy := lockOf(t, q, job.ID)
		if status != "running" || attempts != 1 || lockedBy.String != "someone-else" {
			t.Errorf("row is %s, %d attempts, held by %q; want running, 1, someone-else",
				status, attempts, lockedBy.String)
		}
	})
}

// Extend is what keeps a claim: extended, it outlives LockTimeout, and left
// alone it does not.
func TestExtendKeepsAClaimPastTheLockTimeout(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		clock := time.Now()
		q.now = func() time.Time { return clock }
		q.LockTimeout = 5 * time.Minute

		if err := q.Push(NewJob("work", "default", nil)); err != nil {
			t.Fatal(err)
		}
		held, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}

		// Half an hour, extended every 100 s.
		for i := 0; i < 18; i++ {
			clock = clock.Add(100 * time.Second)
			if err := q.Extend(ctx, held); err != nil {
				t.Fatalf("extension %d: %v", i, err)
			}
			if _, err := q.TryPop(ctx, "w2"); !errors.Is(err, ErrNoJob) {
				t.Fatalf("a claim extended %d s ago was handed out again: %v", 100, err)
			}
		}

		// Twice at the same instant, which on MySQL changes no row.
		if err := q.Extend(ctx, held); err != nil {
			t.Fatalf("a second extension at the same instant: %v", err)
		}

		// Left alone for longer than the timeout, it is somebody else's.
		clock = clock.Add(q.LockTimeout + time.Second)
		taken, err := q.TryPop(ctx, "w2")
		if err != nil {
			t.Fatalf("an expired claim was not handed out again: %v", err)
		}
		if err := q.Extend(ctx, held); !errors.Is(err, ErrLeaseLost) {
			t.Errorf("extending the expired claim returned %v, want ErrLeaseLost", err)
		}
		if err := q.Extend(ctx, taken); err != nil {
			t.Errorf("extending the live claim: %v", err)
		}
	})
}
