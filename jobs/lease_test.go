package jobs

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

// A job that takes longer than LockTimeout must still run once.
//
// The claim lasted LockTimeout from the moment it was made and nothing
// extended it, while a handler may run for thirty minutes against a timeout of
// five. Every other worker's next poll after the timeout took the job again:
// with the timeout at one second and a 3.5 s handler, three copies ran at
// once.
//
// In a synctest bubble: the lease, the handler and the workers' polls keep the
// bubble's time, which stands still while a goroutine waits on the database.
// In real time a second's claim on a loaded CI runner lost to one slow Extend
// (since_confirmed=872ms on SQLite under the jsonv2 canary), and the job ran
// twice for a reason that was the machine's (#292).
func TestAJobLongerThanItsLeaseRunsOnce(t *testing.T) {
	eachSQLQueueInBubble(t, func(t *testing.T, q *SQLQueue) {
		// A second, extended every third of one.
		q.LockTimeout = time.Second

		var runs, running, peak atomic.Int32

		proc := NewJobProcessor(DefaultRetryConfig())
		proc.RegisterHandlerFunc("slow", func(ctx context.Context, job *Job) error {
			runs.Add(1)
			if n := running.Add(1); n > peak.Load() {
				peak.Store(n)
			}
			defer running.Add(-1)

			// Two and a half lock timeouts, and two polls by each of the idle
			// workers.
			select {
			case <-time.After(2500 * time.Millisecond):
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

		workers := make([]*Worker, 4)
		for i := range workers {
			w := NewWorker("lease-test", q, proc)
			w.Start()
			workers[i] = w
		}
		defer func() {
			for _, w := range workers {
				w.Stop()
			}
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, w := range workers {
				_ = w.Wait(stopCtx)
			}
		}()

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

// impatient returns a queue on q's database whose connections give up on a
// lock quickly, and how long a lock has to be held to make one write fail.
// A production connection waits longer, and fails the same way when the wait
// runs out or the database picks it as a deadlock victim.
func impatient(t *testing.T, q *SQLQueue) (*SQLQueue, time.Duration) {
	t.Helper()

	var (
		db   *sql.DB
		err  error
		hold time.Duration
	)
	switch q.dialect {
	case DialectPostgres:
		db, err = sql.Open("pgx", dsnOf(t, q.db)+"&lock_timeout=200")
		hold = 300 * time.Millisecond
	case DialectMySQL:
		// One second is the shortest wait InnoDB can be given.
		db, err = sql.Open("mysql", dsnOf(t, q.db)+"&innodb_lock_wait_timeout=1")
		hold = 1200 * time.Millisecond
	default:
		// No busy_timeout, so SQLITE_BUSY at once.
		var seq int
		var name, file string
		if err := q.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
			t.Fatal(err)
		}
		db, err = sql.Open("sqlite", file)
		hold = 40 * time.Millisecond
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	return NewSQLQueue(db, q.name, q.dialect), hold
}

// A settle that the database refuses because of a lock must end where an
// unrefused one would have: with the outcome written.
//
// Complete ran its UPDATE once. SQLITE_BUSY from SQLite's single writer, a lock
// wait that timed out, or MySQL choosing the statement as a deadlock victim
// ("Error 1213 (40001): Deadlock found when trying to get lock; try restarting
// transaction", seen with workers claiming and settling at once) all ended it
// there. The worker logged the error, the row stayed claimed, and a job that
// had finished ran again when its lock went stale.
func TestASettleRefusedOverALockIsTriedAgain(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		if err := q.Push(NewJob("work", "default", nil)); err != nil {
			t.Fatal(err)
		}
		job, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}

		settler, hold := impatient(t, q)

		// Somebody else has the row locked, for longer than one try waits.
		holder, err := q.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if q.dialect == DialectSQLite {
			// The holder's COMMIT needs SQLite's exclusive lock, which it
			// cannot get while a retry of the settler holds a shared one, so
			// without a busy timeout the holder failed instead (SQLITE_BUSY
			// from Commit, seen on CI). The settler keeps no timeout.
			if _, err := holder.ExecContext(ctx, `PRAGMA busy_timeout = 5000`); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := holder.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, q.rebind(`UPDATE tjo_jobs SET updated_at = updated_at WHERE id = ?`), job.ID); err != nil {
			t.Fatal(err)
		}
		released := make(chan error, 1)
		go func() {
			time.Sleep(hold)
			released <- tx.Commit()
		}()

		if err := settler.Complete(ctx, job); err != nil {
			t.Errorf("Complete gave up on a lock that was released %s later: %v", hold, err)
		}
		if err := <-released; err != nil {
			t.Fatal(err)
		}
		if q.dialect == DialectSQLite {
			if _, err := holder.ExecContext(ctx, `PRAGMA busy_timeout = 0`); err != nil {
				t.Fatal(err)
			}
		}
		if err := holder.Close(); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := lockOf(t, q, job.ID); status != "completed" {
			t.Errorf("row is %s, want completed", status)
		}
	})
}

// A claim that is cut short by its caller's deadline must not leave the row
// claimed by nobody.
//
// The claim ran under the caller's context, and only the read-back on SQLite
// was shielded from it. A deadline landing while the claiming statement was in
// flight returned an error for a claim the database had made: of 3000 jobs
// popped under deadlines of a few milliseconds, several were left 'running'
// under a token no caller ever received, an attempt spent, until LockTimeout.
// A worker being stopped is a Pop being cancelled, so this is what a shutdown
// did.
func TestAClaimCutShortByItsDeadlineIsNotLeftClaimed(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		const jobs = 3000
		tx, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < jobs; i++ {
			if err := q.PushTx(ctx, tx, NewJob("work", "default", nil)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// Workers that pop under deadlines about as long as a claim takes, and
		// complete whatever they are given.
		var wg sync.WaitGroup
		stop := time.Now().Add(3 * time.Second)
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; time.Now().Before(stop); i++ {
					deadline := time.Duration(500+(i*37+w*101)%6000) * time.Microsecond
					short, cancel := context.WithTimeout(ctx, deadline)
					job, err := q.TryPop(short, "w")
					cancel()
					if err != nil {
						continue
					}
					if err := q.Complete(ctx, job); err != nil {
						t.Errorf("Complete: %v", err)
					}
				}
			}(w)
		}
		wg.Wait()

		// Everything handed out was completed, so a row still running is one
		// that was claimed and handed to nobody.
		if n := q.CountByStatus(JobStatusRunning); n != 0 {
			t.Errorf("%d of %d rows are claimed and nobody holds them", n, jobs)
		}
	})
}

// A job whose worker disappeared goes back to the queue while it has attempts
// left, and fails, visibly, when it has none.
//
// Recovery took an expired claim whatever its attempts said. A job enqueued
// with max_attempts = 1 ran again after every crash (attempt 2 of 1, then 3 of
// 1), and a job that took its worker down with it was handed to the next
// worker for ever.
func TestAnAbandonedJobWithNoAttemptsLeftFailsAndIsNotRunAgain(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		clock := time.Now()
		q.now = func() time.Time { return clock }

		job := NewJob("payout", "default", nil)
		job.MaxAttempts = 2
		if err := q.Push(job); err != nil {
			t.Fatal(err)
		}

		// The first worker takes it and is never heard from again.
		if _, err := q.TryPop(ctx, "w1"); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(q.LockTimeout + time.Second)

		// One attempt left: back in the queue, and the lost attempt counted.
		second, err := q.TryPop(ctx, "w2")
		if err != nil {
			t.Fatalf("an abandoned job with an attempt left was not recovered: %v", err)
		}
		if second.Attempts != 2 {
			t.Errorf("Attempts = %d, want 2: the abandoned run was an attempt", second.Attempts)
		}

		// That worker is lost too, and there are no attempts left.
		clock = clock.Add(q.LockTimeout + time.Second)
		if again, err := q.TryPop(ctx, "w3"); !errors.Is(err, ErrNoJob) {
			t.Fatalf("a job abandoned on its last attempt was handed out again: %+v, %v", again, err)
		}

		var lastError sql.NullString
		status, attempts, _ := lockOf(t, q, job.ID)
		if err := q.db.QueryRow(q.rebind(`SELECT last_error FROM tjo_jobs WHERE id = ?`), job.ID).Scan(&lastError); err != nil {
			t.Fatal(err)
		}
		if status != "failed" || attempts != 2 || lastError.String != abandoned {
			t.Errorf("row is %s, %d attempts, last_error %q; want failed, 2 and the reason", status, attempts, lastError.String)
		}

		// Failed is where an operator can find it and decide.
		if err := q.Retry(ctx, job.ID); err != nil {
			t.Errorf("Retry: %v", err)
		}
		if _, err := q.TryPop(ctx, "w4"); err != nil {
			t.Errorf("a retried job was not claimable: %v", err)
		}
	})
}

// An idle poll on SQLite must not acquire the database's write lock when there
// are no pending jobs, no expired claims and no legacy statuses to fold.
//
// Previously sweep ran two unconditional UPDATEs and claimSQLite ran an UPDATE
// even on an empty queue, so idle workers contended with a running worker's
// Extend on SQLite's single writer (#190).
func TestIdlePollDoesNotTakeSQLiteWriteLock(t *testing.T) {
	q := sqliteQueue(t)
	ctx := context.Background()

	if err := q.Push(NewJob("work", "default", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := q.TryPop(ctx, "w1"); err != nil {
		t.Fatal(err)
	}

	// Hold SQLite's RESERVED write lock on a second connection. Readers
	// (SELECT) still succeed while any write (UPDATE) fails immediately with
	// SQLITE_BUSY because q's connection has no busy_timeout.
	var seq int
	var name, file string
	if err := q.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	writer, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	conn, err := writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `ROLLBACK`) }()

	// Reset swept so TryPop exercises both sweep and claimSQLite.
	q.sweepMu.Lock()
	q.swept = time.Time{}
	q.sweepMu.Unlock()

	if _, err := q.TryPop(ctx, "idle-worker"); !errors.Is(err, ErrNoJob) {
		t.Fatalf("idle TryPop under write lock = %v, want ErrNoJob", err)
	}
}

type slowExtendQueue struct {
	Queue
	lease  time.Duration
	extend func(ctx context.Context, job *Job) error
}

func (q *slowExtendQueue) Lease() time.Duration { return q.lease }
func (q *slowExtendQueue) Extend(ctx context.Context, job *Job) error {
	return q.extend(ctx, job)
}
func (q *slowExtendQueue) Release(context.Context, *Job) error { return nil }

// A single slow Extend that finishes before the lease expires must not cancel
// the handler.
//
// keepLease previously gave Extend a context timeout equal to every (= lease/3).
// When one call hit that deadline, since_confirmed was already >= 2*every ==
// lease-every, so the handler was cancelled on the first timeout with no retry
// even though a third of the lease still remained (#190).
func TestKeepLeaseSurvivesSingleSlowExtend(t *testing.T) {
	mem := NewMemoryQueue("slow-extend")
	var calls atomic.Int32
	q := &slowExtendQueue{
		Queue: mem,
		lease: 300 * time.Millisecond,
		extend: func(ctx context.Context, _ *Job) error {
			if calls.Add(1) == 1 {
				// Slower than lease/3 (100ms), well within the safe window.
				select {
				case <-time.After(140 * time.Millisecond):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}

	done := make(chan error, 1)
	proc := NewJobProcessor(DefaultRetryConfig())
	proc.RegisterHandlerFunc("slow", func(ctx context.Context, _ *Job) error {
		select {
		case <-time.After(450 * time.Millisecond):
			done <- nil
			return nil
		case <-ctx.Done():
			done <- context.Cause(ctx)
			return ctx.Err()
		}
	})

	if err := mem.Push(NewJob("slow", "slow-extend", nil)); err != nil {
		t.Fatal(err)
	}
	w := NewWorker("slow-extend-worker", q, proc)
	w.Start()
	defer func() {
		w.Stop()
		_ = w.Wait(context.Background())
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handler was cancelled during a recoverable slow Extend: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for handler")
	}
}

func TestKeepLeaseRetriesFastTransientErrorBeforeExpiry(t *testing.T) {
	mem := NewMemoryQueue("retry-extend")
	var calls atomic.Int32
	q := &slowExtendQueue{
		Queue: mem,
		lease: 300 * time.Millisecond,
		extend: func(context.Context, *Job) error {
			if calls.Add(1) <= 2 {
				return errors.New("transient lock contention")
			}
			return nil
		},
	}

	done := make(chan error, 1)
	proc := NewJobProcessor(DefaultRetryConfig())
	proc.RegisterHandlerFunc("work", func(ctx context.Context, _ *Job) error {
		select {
		case <-time.After(450 * time.Millisecond):
			done <- nil
			return nil
		case <-ctx.Done():
			done <- context.Cause(ctx)
			return ctx.Err()
		}
	})

	if err := mem.Push(NewJob("work", "retry-extend", nil)); err != nil {
		t.Fatal(err)
	}
	w := NewWorker("retry-extend-worker", q, proc)
	w.Start()
	defer func() {
		w.Stop()
		_ = w.Wait(context.Background())
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handler was cancelled despite recoverable transient Extend errors: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for handler")
	}
	if got := calls.Load(); got < 3 {
		t.Fatalf("Extend called %d times, want at least 3", got)
	}
}

func TestKeepLeaseCancelsBeforeLeaseExpiresWhenDatabaseIsDown(t *testing.T) {
	mem := NewMemoryQueue("down-extend")
	const lease = 300 * time.Millisecond
	q := &slowExtendQueue{
		Queue: mem,
		lease: lease,
		extend: func(ctx context.Context, _ *Job) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}

	started := make(chan time.Time, 1)
	cancelled := make(chan error, 1)
	proc := NewJobProcessor(DefaultRetryConfig())
	proc.RegisterHandlerFunc("work", func(ctx context.Context, _ *Job) error {
		started <- time.Now()
		select {
		case <-ctx.Done():
			cancelled <- context.Cause(ctx)
			return ctx.Err()
		case <-time.After(2 * time.Second):
			cancelled <- nil
			return nil
		}
	})

	if err := mem.Push(NewJob("work", "down-extend", nil)); err != nil {
		t.Fatal(err)
	}
	w := NewWorker("down-extend-worker", q, proc)
	w.Start()
	defer func() {
		w.Stop()
		_ = w.Wait(context.Background())
	}()

	t0 := <-started
	select {
	case err := <-cancelled:
		elapsed := time.Since(t0)
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("handler cancelled with %v, want ErrLeaseLost", err)
		}
		if elapsed >= lease+50*time.Millisecond {
			t.Fatalf("handler cancelled after %s, expected before lease %s", elapsed, lease)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handler cancellation")
	}
}

// lateAnswerQueue claims at once and hands the job over late, as one slow
// round trip to the database does: the claim's locked_at is already counting
// down when Pop returns. It records when the claim was asked for and when each
// Extend of it was confirmed.
type lateAnswerQueue struct {
	*SQLQueue
	delay time.Duration

	mu       sync.Mutex
	asked    time.Time
	extended []time.Time
}

func (l *lateAnswerQueue) Pop(ctx context.Context) (*Job, error) {
	l.mu.Lock()
	l.asked = time.Now()
	l.mu.Unlock()
	job, err := l.SQLQueue.Pop(ctx)
	if err == nil {
		time.Sleep(l.delay)
	}
	return job, err
}

func (l *lateAnswerQueue) Extend(ctx context.Context, job *Job) error {
	err := l.SQLQueue.Extend(ctx, job)
	if err == nil {
		l.mu.Lock()
		l.extended = append(l.extended, time.Now())
		l.mu.Unlock()
	}
	return err
}

// The worker dated a claim from when Pop returned and waited a third of the
// lease from there before its first Extend. The row was dated when the claim
// was made. With the answer three quarters of a lease late, the first Extend
// came after the claim had expired, when any other worker could have taken
// the job: the same shape as the scheduler's overlap lock (#292). In a
// synctest bubble, so the late answer and the lease are on its clock.
func TestAClaimAnsweredLateIsExtendedBeforeItExpires(t *testing.T) {
	synctest.Test(t, claimAnsweredLate)
}

func claimAnsweredLate(t *testing.T) {
	const lease = 1500 * time.Millisecond
	sq := sqliteQueue(t)
	sq.LockTimeout = lease
	q := &lateAnswerQueue{SQLQueue: sq, delay: lease * 3 / 4}

	done := make(chan struct{})
	var cancelled atomic.Bool
	proc := NewJobProcessor(DefaultRetryConfig())
	proc.RegisterHandlerFunc("held", func(ctx context.Context, job *Job) error {
		defer close(done)
		select {
		case <-time.After(lease / 2):
			return nil
		case <-ctx.Done():
			cancelled.Store(true)
			return ctx.Err()
		}
	})
	if err := q.Push(NewJob("held", "default", nil)); err != nil {
		t.Fatal(err)
	}

	w := NewWorker("late-answer", q, proc)
	w.Start()
	defer func() {
		w.Stop()
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = w.Wait(stopCtx)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not run")
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if cancelled.Load() {
		t.Fatal("the handler was cancelled: its claim was not kept")
	}
	if len(q.extended) == 0 {
		t.Fatal("the claim was never extended")
	}
	if first := q.extended[0].Sub(q.asked); first >= lease {
		t.Fatalf("the first Extend was confirmed %v after the claim was asked for, past its %v lease", first.Round(time.Millisecond), lease)
	}
}

// eachSQLQueueInBubble is eachSQLQueue, with each queue opened and used inside
// a synctest bubble. A server's database is made outside it, so that what the
// first connection initialises for the whole process (the resolver's state)
// belongs to no bubble.
func eachSQLQueueInBubble(t *testing.T, fn func(t *testing.T, q *SQLQueue)) {
	t.Helper()
	inBubble := func(t *testing.T, driver, dsn string, dialect Dialect, server bool) {
		synctest.Test(t, func(t *testing.T) {
			db, err := sql.Open(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			if driver == "sqlite" {
				db.SetMaxOpenConns(1) // as sqliteQueue
			}
			if server {
				ownDSN.Store(db, dsn)
			}
			t.Cleanup(func() {
				ownDSN.Delete(db)
				db.Close()
			})
			q := NewSQLQueue(db, "default", dialect)
			if err := q.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			fn(t, q)
		})
	}
	t.Run("sqlite", func(t *testing.T) {
		inBubble(t, "sqlite", filepath.Join(t.TempDir(), "jobs.db"), DialectSQLite, false)
	})
	for _, srv := range []struct {
		name, env, driver string
		dialect           Dialect
	}{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", DialectPostgres},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", DialectMySQL},
	} {
		t.Run(srv.name, func(t *testing.T) {
			dsn := os.Getenv(srv.env)
			if dsn == "" {
				t.Skipf("%s is not set", srv.env)
			}
			inBubble(t, srv.driver, testdb.Isolate(t, srv.driver, dsn), srv.dialect, true)
		})
	}
}
