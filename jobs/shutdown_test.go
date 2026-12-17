package jobs

import (
	"context"
	"testing"
	"time"
)

// sqlManager is a JobManager on q with one worker, as tjo.New wires it.
func sqlManager(q *SQLQueue) *JobManager {
	cfg := DefaultManagerConfig()
	cfg.DefaultWorkers = 1
	cfg.MaxQueueSize = 0
	cfg.NewQueue = func(string) Queue { return q }
	return NewJobManager(cfg)
}

// A job that is running when the process is told to stop is given the time
// there is to finish.
//
// Stopping a worker cancelled the context its handler was running under. The
// handler returned "context canceled", and that was recorded as a failed
// attempt: with max_attempts = 1 the job was 'failed' after a deploy it had
// nothing to do with.
func TestShutdownLetsARunningJobFinish(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		jm := sqlManager(q)

		started := make(chan struct{})
		jm.RegisterHandlerFunc("payout", func(ctx context.Context, job *Job) error {
			close(started)
			select {
			case <-time.After(300 * time.Millisecond):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})

		job := NewJob("payout", "", nil)
		job.MaxAttempts = 1
		if err := jm.Enqueue(job); err != nil {
			t.Fatal(err)
		}
		if err := jm.Start(); err != nil {
			t.Fatal(err)
		}
		<-started

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := jm.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}

		if status, attempts, _ := lockOf(t, q, job.ID); status != "completed" || attempts != 1 {
			t.Errorf("row is %s with %d attempts after a shutdown that had 5 s for a 300 ms job; want completed with 1",
				status, attempts)
		}
	})
}

// A job still running when the time to stop runs out goes back to the queue,
// with its attempt, and runs after the restart. It has not failed.
func TestShutdownReturnsAJobThatOutlivesTheDeadline(t *testing.T) {
	handlers := map[string]func(ctx context.Context, finished chan<- struct{}) error{
		// One that stops when it is told to.
		"a handler that honours its context": func(ctx context.Context, finished chan<- struct{}) error {
			defer close(finished)
			<-ctx.Done()
			return ctx.Err()
		},
		// And one that does not look, and reports success long after the
		// shutdown has given up on it. Its job was given back, so that success
		// must not be written over the job's place in the queue.
		"a handler that ignores its context": func(ctx context.Context, finished chan<- struct{}) error {
			defer close(finished)
			time.Sleep(1500 * time.Millisecond)
			return nil
		},
	}

	for name, handle := range handlers {
		t.Run(name, func(t *testing.T) {
			eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
				jm := sqlManager(q)

				started := make(chan struct{})
				finished := make(chan struct{})
				jm.RegisterHandlerFunc("payout", func(ctx context.Context, job *Job) error {
					close(started)
					return handle(ctx, finished)
				})

				job := NewJob("payout", "", nil)
				job.MaxAttempts = 1
				if err := jm.Enqueue(job); err != nil {
					t.Fatal(err)
				}
				if err := jm.Start(); err != nil {
					t.Fatal(err)
				}
				<-started

				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancel()
				begun := time.Now()
				if err := jm.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(begun); took > time.Second {
					t.Errorf("Shutdown took %s with a deadline of 200 ms", took)
				}

				// Whatever the handler does from here on, the job is waiting.
				<-finished
				time.Sleep(100 * time.Millisecond)

				status, attempts, lockedBy := lockOf(t, q, job.ID)
				if status != "pending" || attempts != 0 || lockedBy.Valid {
					t.Fatalf("row is %s, %d attempts, held by %q; want pending, 0 and nobody: the job was cut off, not failed",
						status, attempts, lockedBy.String)
				}

				// After the restart it runs, on the one attempt it has.
				after := sqlManager(q)
				after.RegisterHandlerFunc("payout", func(context.Context, *Job) error { return nil })
				if err := after.Start(); err != nil {
					t.Fatal(err)
				}
				defer after.Stop()

				waitFor(t, "the job to run after the restart", func() bool {
					return q.CountByStatus(JobStatusCompleted) == 1
				})
				if _, attempts, _ := lockOf(t, q, job.ID); attempts != 1 {
					t.Errorf("attempts = %d after it ran, want 1", attempts)
				}
			})
		})
	}
}

// A worker told to stop while it is claiming a job does not run it and does
// not keep it.
func TestAJobClaimedWhileStoppingGoesBack(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		proc := NewJobProcessor(DefaultRetryConfig())
		proc.RegisterHandlerFunc("work", func(context.Context, *Job) error {
			t.Error("a worker that had been stopped ran a job")
			return nil
		})

		job := NewJob("work", "default", nil)
		if err := q.Push(job); err != nil {
			t.Fatal(err)
		}

		// The claim is made, and the stop arrives before the worker looks at
		// what it was handed.
		w := NewWorker("stopping", stopsOnPop{q, nil}, proc)
		w.queue = stopsOnPop{q, w}
		w.processNextJob()

		if status, attempts, lockedBy := lockOf(t, q, job.ID); status != "pending" || attempts != 0 || lockedBy.Valid {
			t.Errorf("row is %s, %d attempts, held by %q; want pending, 0 and nobody", status, attempts, lockedBy.String)
		}
	})
}

// stopsOnPop is an SQLQueue whose Pop returns just as its worker is stopped.
type stopsOnPop struct {
	*SQLQueue
	w *Worker
}

func (s stopsOnPop) Pop(ctx context.Context) (*Job, error) {
	job, err := s.SQLQueue.Pop(ctx)
	s.w.Stop()
	return job, err
}

// A job that is finishing during a shutdown can still enqueue the job that
// follows it.
//
// Shutdown held the manager's lock while it waited for jobs in flight, and
// Enqueue takes that lock. A handler that ended by enqueueing its follow-up
// (pay out, then reconcile) stood still until the deadline, and was then
// given up on: the shutdown had been waiting for a job that was waiting for
// the shutdown.
func TestAJobFinishingDuringShutdownCanEnqueueItsFollowUp(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		jm := sqlManager(q)

		started := make(chan struct{})
		proceed := make(chan struct{})
		jm.RegisterHandlerFunc("payout", func(ctx context.Context, job *Job) error {
			close(started)
			<-proceed
			return jm.Enqueue(NewJob("reconcile", "", nil))
		})

		job := NewJob("payout", "", nil)
		job.MaxAttempts = 1
		if err := jm.Enqueue(job); err != nil {
			t.Fatal(err)
		}
		if err := jm.Start(); err != nil {
			t.Fatal(err)
		}
		<-started

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		stopped := make(chan time.Duration, 1)
		go func() {
			begun := time.Now()
			jm.Shutdown(ctx)
			stopped <- time.Since(begun)
		}()

		// The shutdown is waiting for the job by now.
		time.Sleep(200 * time.Millisecond)
		close(proceed)

		if took := <-stopped; took > 2*time.Second {
			t.Errorf("Shutdown took %s: the job could not finish until the deadline let go of it", took)
		}
		if status, attempts, _ := lockOf(t, q, job.ID); status != "completed" || attempts != 1 {
			t.Errorf("the job is %s with %d attempts, want completed with 1", status, attempts)
		}
		if n := q.Size(); n != 1 {
			t.Errorf("%d jobs waiting, want the follow-up", n)
		}
	})
}
