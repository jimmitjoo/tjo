package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/internal/testdb"
	_ "modernc.org/sqlite"
)

func sqliteQueue(t *testing.T) *SQLQueue {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	// One writer, as SQLite wants; a symmetric pool serialises badly and the
	// claim below relies on write serialisation for its exclusivity.
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })

	q := NewSQLQueue(db, "default", DialectSQLite)
	if err := q.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return q
}

func postgresQueue(t *testing.T) *SQLQueue {
	t.Helper()

	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}

	q := NewSQLQueue(serverDB(t, "pgx", dsn), "default", DialectPostgres)
	if err := q.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return q
}

// mysqlQueue is postgresQueue for MySQL. It runs where TJO_TEST_MYSQL_DSN is
// set, which CI does for the root module, for example
//
//	TJO_TEST_MYSQL_DSN='root:secret@tcp(127.0.0.1:3306)/tjotest?parseTime=true&loc=UTC'
//
// parseTime and loc=UTC are what the framework's own DSN sets.
func mysqlQueue(t *testing.T) *SQLQueue {
	t.Helper()
	return mysqlQueueOn(t, "TJO_TEST_MYSQL_DSN", false)
}

// mysqlQueueOn opens a queue on the MySQL or MariaDB server env names. With
// foundRows the DSN gets clientFoundRows=true, under which MySQL counts a row
// an upsert found but did not change as affected: a decision taken from a row
// count holds in one mode and not the other (#439, AGENTS.md item 2).
func mysqlQueueOn(t *testing.T, env string, foundRows bool) *SQLQueue {
	t.Helper()

	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skip(env + " is not set")
	}
	if foundRows {
		dsn = withFoundRows(dsn)
	}

	q := NewSQLQueue(serverDB(t, "mysql", dsn), "default", DialectMySQL)
	if err := q.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return q
}

// withFoundRows adds clientFoundRows=true to a go-sql-driver DSN.
func withFoundRows(dsn string) string {
	if strings.Contains(dsn, "?") {
		return dsn + "&clientFoundRows=true"
	}
	return dsn + "?clientFoundRows=true"
}

// serverDB opens a database of the test's own on the server dsn names, and
// records its DSN for the tests that open a second connection to it.
//
// The package's tests used to create and drop tjo_jobs in the DSN's own
// database, and so did webhook's and payments': two runs against one server,
// or two packages at once, dropped each other's table mid-test (#255).
func serverDB(t testing.TB, driver, dsn string) *sql.DB {
	t.Helper()
	dsn = testdb.Isolate(t, driver, dsn)
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}
	ownDSN.Store(db, dsn)
	t.Cleanup(func() {
		ownDSN.Delete(db)
		db.Close()
	})
	return db
}

// ownDSN maps each handle serverDB opened to the DSN it opened it with.
var ownDSN sync.Map

// dsnOf is the DSN db was opened with by serverDB.
func dsnOf(t testing.TB, db *sql.DB) string {
	t.Helper()
	dsn, ok := ownDSN.Load(db)
	if !ok {
		t.Fatal("not a handle from serverDB")
	}
	return dsn.(string)
}

// eachSQLQueue runs fn against SQLite, PostgreSQL and MySQL. The two servers
// skip unless their DSN is set. A guarantee about claiming or settling that is
// only tested on SQLite is tested on the one database that gets it from a
// single writer instead of from row locks.
func eachSQLQueue(t *testing.T, fn func(t *testing.T, q *SQLQueue)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) { fn(t, sqliteQueue(t)) })
	t.Run("postgres", func(t *testing.T) { fn(t, postgresQueue(t)) })
	t.Run("mysql", func(t *testing.T) { fn(t, mysqlQueue(t)) })
	t.Run("mysql-foundrows", func(t *testing.T) { fn(t, mysqlQueueOn(t, "TJO_TEST_MYSQL_DSN", true)) })
}

// TestPushTxRollbackDoesNotEnqueue is the whole reason this queue exists.
//
// An enqueue that opens its own connection cannot participate in the
// transaction that motivated the job, so rolling back the data leaves the job
// behind: the user was never created and the welcome email sends anyway. This
// asserts the insert dies with the transaction.
func TestPushTxRollbackDoesNotEnqueue(t *testing.T) {
	q := sqliteQueue(t)
	ctx := context.Background()

	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	job := NewJob("welcome-email", "default", map[string]any{"user": 1})
	if err := q.PushTx(ctx, tx, job); err != nil {
		t.Fatal(err)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	if n := q.Size(); n != 0 {
		t.Fatalf("%d jobs survived a rolled-back transaction", n)
	}
	if _, err := q.TryPop(ctx, "w1"); !errors.Is(err, ErrNoJob) {
		t.Fatalf("TryPop returned %v, want ErrNoJob", err)
	}
}

func TestPushTxCommitEnqueues(t *testing.T) {
	q := sqliteQueue(t)
	ctx := context.Background()

	tx, _ := q.db.BeginTx(ctx, nil)
	job := NewJob("welcome-email", "default", map[string]any{"user": 1})
	if err := q.PushTx(ctx, tx, job); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	got, err := q.TryPop(ctx, "w1")
	if err != nil {
		t.Fatalf("TryPop: %v", err)
	}
	if got.Type != "welcome-email" {
		t.Errorf("Type = %q", got.Type)
	}
	if got.Payload["user"] != float64(1) {
		t.Errorf("payload did not survive the round trip: %v", got.Payload)
	}
	if got.Attempts != 1 {
		t.Errorf("Attempts = %d, want 1 -- claiming counts as an attempt", got.Attempts)
	}
}

// Two workers must never receive the same job. On SQLite this rests on the
// claim being a single UPDATE serialised by the write lock rather than a SELECT
// followed by an UPDATE, which would let both see the row as claimable.
func TestConcurrentClaimsAreExclusive(t *testing.T) {
	q := sqliteQueue(t)
	ctx := context.Background()

	const jobs = 40
	for i := 0; i < jobs; i++ {
		if err := q.Push(NewJob("work", "default", map[string]any{"n": i})); err != nil {
			t.Fatal(err)
		}
	}

	var (
		mu     sync.Mutex
		claims = map[string]int{}
		wg     sync.WaitGroup
	)

	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for {
				job, err := q.TryPop(ctx, fmt.Sprintf("w%d", w))
				if errors.Is(err, ErrNoJob) {
					return
				}
				if err != nil {
					t.Errorf("TryPop: %v", err)
					return
				}
				mu.Lock()
				claims[job.ID]++
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	if len(claims) != jobs {
		t.Errorf("claimed %d distinct jobs, want %d", len(claims), jobs)
	}
	for id, n := range claims {
		if n > 1 {
			t.Errorf("job %s was claimed %d times", id, n)
		}
	}
}

// A worker that dies mid-job must not strand it. The lock timeout is what
// bounds that, and it is why jobs have to be idempotent.
//
// On the queue's clock, not the wall clock: with a 50 ms lease and a sleep,
// a slow runner spent the lease inside the first TryPop (the claim is
// stamped when TryPop starts), and the second TryPop then rightly took the
// job (#449).
func TestStaleClaimsBecomeAvailableAgain(t *testing.T) {
	q := sqliteQueue(t)
	clock := time.Now()
	q.now = func() time.Time { return clock }
	q.LockTimeout = 5 * time.Minute
	ctx := context.Background()

	if err := q.Push(NewJob("work", "default", nil)); err != nil {
		t.Fatal(err)
	}

	first, err := q.TryPop(ctx, "doomed-worker")
	if err != nil {
		t.Fatal(err)
	}

	// Still claimed until the lock timeout, so nobody else may take it.
	clock = clock.Add(q.LockTimeout - time.Second)
	if _, err := q.TryPop(ctx, "other"); !errors.Is(err, ErrNoJob) {
		t.Fatalf("a claimed job was handed out again before its lease ran out: %v", err)
	}

	// Back in the queue within the lease and one sweep interval: the TryPop
	// above swept, and the next sweep is due maxSweepEvery after it.
	clock = clock.Add(maxSweepEvery + time.Second)
	second, err := q.TryPop(ctx, "recovering-worker")
	if err != nil {
		t.Fatalf("a job whose worker died was not recovered: %v", err)
	}
	if second.ID != first.ID {
		t.Errorf("recovered %s, want %s", second.ID, first.ID)
	}
	if second.Attempts != 2 {
		t.Errorf("Attempts = %d, want 2 -- recovery is a second attempt", second.Attempts)
	}
}

func TestFailRetriesThenGivesUp(t *testing.T) {
	q := sqliteQueue(t)
	ctx := context.Background()

	job := NewJob("work", "default", nil)
	job.MaxAttempts = 2
	if err := q.Push(job); err != nil {
		t.Fatal(err)
	}

	claimed, err := q.TryPop(ctx, "w1")
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Fail(ctx, claimed, errors.New("downstream is down")); err != nil {
		t.Fatal(err)
	}
	if n := q.CountByStatus(JobStatusRetrying); n != 1 {
		t.Fatalf("retrying = %d, want 1", n)
	}

	// Backoff means it is not immediately claimable, which is what stops one
	// broken downstream becoming a denial of service against it.
	if _, err := q.TryPop(ctx, "w1"); !errors.Is(err, ErrNoJob) {
		t.Error("a job scheduled for retry was claimable immediately")
	}

	// The second and last attempt, once the backoff has passed.
	if _, err := q.db.Exec(`UPDATE tjo_jobs SET scheduled_at = ?`, time.Now().UTC().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	claimed, err = q.TryPop(ctx, "w1")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Fail(ctx, claimed, errors.New("still down")); err != nil {
		t.Fatal(err)
	}
	if n := q.CountByStatus(JobStatusFailed); n != 1 {
		t.Errorf("failed = %d, want 1", n)
	}
}

func TestCompleteRemovesTheJobFromTheQueue(t *testing.T) {
	q := sqliteQueue(t)
	ctx := context.Background()

	if err := q.Push(NewJob("work", "default", nil)); err != nil {
		t.Fatal(err)
	}
	job, err := q.TryPop(ctx, "w1")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Complete(ctx, job); err != nil {
		t.Fatal(err)
	}

	if n := q.Size(); n != 0 {
		t.Errorf("Size() = %d after completion, want 0", n)
	}
	if n := q.CountByStatus(JobStatusCompleted); n != 1 {
		t.Errorf("completed = %d, want 1", n)
	}
}

// A delayed job waits for its time and then runs.
//
// This used to assert only the first half, with a job an hour away, and that
// half passed for the wrong reason: WithScheduledAt marks the job 'scheduled',
// the claim took 'pending' and 'retrying', so the job was not claimed early
// because it was never going to be claimed at all.
func TestADelayedJobIsClaimedWhenItsTimeComesAndNotBefore(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		due := time.Now().Add(400 * time.Millisecond)
		job := NewJob("work", "default", nil).WithScheduledAt(due)
		if err := q.Push(job); err != nil {
			t.Fatal(err)
		}

		if _, err := q.TryPop(ctx, "w1"); !errors.Is(err, ErrNoJob) {
			t.Fatalf("a job scheduled for later was claimed now: %v", err)
		}
		if n := q.Size(); n != 1 {
			t.Errorf("Size() = %d, want 1: a delayed job is waiting", n)
		}

		time.Sleep(time.Until(due) + 100*time.Millisecond)

		got, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatalf("a delayed job was not claimable after its time: %v", err)
		}
		if got.ID != job.ID {
			t.Errorf("claimed %s, want %s", got.ID, job.ID)
		}
	})
}

// The same through the path an application takes: JobManager.EnqueueIn and a
// worker. With a database this job stayed at 'scheduled' and never ran; it was
// still there six seconds after a 10 ms delay.
func TestEnqueueInRunsTheJobOnAnSQLQueue(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		cfg := DefaultManagerConfig()
		cfg.DefaultWorkers = 2
		cfg.MaxQueueSize = 0
		cfg.NewQueue = func(string) Queue { return q }
		jm := NewJobManager(cfg)

		ran := make(chan struct{}, 1)
		jm.RegisterHandlerFunc("later", func(context.Context, *Job) error {
			ran <- struct{}{}
			return nil
		})
		if err := jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer jm.Stop()

		if err := jm.EnqueueIn(NewJob("later", "", nil), 10*time.Millisecond); err != nil {
			t.Fatal(err)
		}

		select {
		case <-ran:
		case <-time.After(5 * time.Second):
			t.Fatal("a job enqueued with a 10 ms delay had not run after 5 s")
		}
	})
}

// Rows written as 'scheduled' before the fix, or by an older binary during a
// rolling deploy, must still run.
func TestARowStoredAsScheduledIsStillClaimed(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		job := NewJob("work", "default", nil)
		if err := q.Push(job); err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(q.rebind(
			`UPDATE tjo_jobs SET status = 'scheduled', scheduled_at = ? WHERE id = ?`),
			time.Now().UTC().Add(-time.Minute), job.ID); err != nil {
			t.Fatal(err)
		}

		got, err := q.TryPop(context.Background(), "w1")
		if err != nil {
			t.Fatalf("a due row at status 'scheduled' was not claimed: %v", err)
		}
		if got.ID != job.ID {
			t.Errorf("claimed %s, want %s", got.ID, job.ID)
		}
	})
}

// SQLQueue must satisfy the existing Queue interface, so it drops into the
// worker pool without changing it, and TxEnqueuer, which is the new capability.
var (
	_ Queue      = (*SQLQueue)(nil)
	_ TxEnqueuer = (*SQLQueue)(nil)
)

// The same guarantees on PostgreSQL, where exclusivity comes from
// FOR UPDATE SKIP LOCKED rather than from SQLite's single writer. Skips unless
// TJO_TEST_POSTGRES_DSN is set; CI sets it.
func TestPostgresClaimsAreExclusive(t *testing.T) {
	q := postgresQueue(t)
	ctx := context.Background()

	const jobs = 40
	for i := 0; i < jobs; i++ {
		if err := q.Push(NewJob("work", "default", map[string]any{"n": i})); err != nil {
			t.Fatal(err)
		}
	}

	var (
		mu     sync.Mutex
		claims = map[string]int{}
		wg     sync.WaitGroup
	)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for {
				job, err := q.TryPop(ctx, fmt.Sprintf("w%d", w))
				if errors.Is(err, ErrNoJob) {
					return
				}
				if err != nil {
					t.Errorf("TryPop: %v", err)
					return
				}
				mu.Lock()
				claims[job.ID]++
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	if len(claims) != jobs {
		t.Errorf("claimed %d distinct jobs, want %d", len(claims), jobs)
	}
	for id, n := range claims {
		if n > 1 {
			t.Errorf("job %s was claimed %d times", id, n)
		}
	}
}

func TestPostgresPushTxRollbackDoesNotEnqueue(t *testing.T) {
	q := postgresQueue(t)
	ctx := context.Background()

	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.PushTx(ctx, tx, NewJob("welcome-email", "default", nil)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	if n := q.Size(); n != 0 {
		t.Fatalf("%d jobs survived a rolled-back transaction", n)
	}
}

// TestConcurrentPopsAreExclusive is TestConcurrentClaimsAreExclusive through
// Pop, the path Worker takes. Pop claimed under one fixed name, "pop", and the
// SQLite claim reads its row back by that name, so a worker could read back
// the row another worker had just claimed: one job ran twice and the other sat
// claimed until its lock went stale. Harmless with one worker, and the
// default once tjo.New staffs an SQLQueue with five (issue #98).
func TestConcurrentPopsAreExclusive(t *testing.T) {
	q := sqliteQueue(t)

	const jobs = 40
	for i := 0; i < jobs; i++ {
		if err := q.Push(NewJob("work", "default", map[string]any{"n": i})); err != nil {
			t.Fatal(err)
		}
	}

	var (
		mu     sync.Mutex
		claims = map[string]int{}
		total  int
		wg     sync.WaitGroup
	)

	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				done := total >= jobs
				mu.Unlock()
				if done {
					return
				}

				// Short, so some deadlines land between a claim and its
				// read-back. That used to strand the claimed row until
				// LockTimeout, and it would count here as missing.
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				job, err := q.Pop(ctx)
				cancel()
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) {
						return
					}
					t.Errorf("Pop: %v", err)
					return
				}
				mu.Lock()
				claims[job.ID]++
				total++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(claims) != jobs {
		t.Errorf("claimed %d distinct jobs, want %d", len(claims), jobs)
	}
	for id, n := range claims {
		if n > 1 {
			t.Errorf("job %s was claimed %d times", id, n)
		}
	}
}

// Jobs of one priority run in the order they were enqueued. MySQL's DATETIME
// without a precision keeps whole seconds, so jobs enqueued within one second
// shared a created_at and were claimed in whatever order the index held them.
func TestJobsEnqueuedInTheSameSecondAreClaimedInOrder(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		// Start of a second, so that a few milliseconds cannot straddle one.
		base := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)

		var want []string
		for i := 0; i < 20; i++ {
			job := NewJob("work", "default", nil)
			job.CreatedAt = base.Add(time.Duration(i) * time.Millisecond)
			if err := q.Push(job); err != nil {
				t.Fatal(err)
			}
			want = append(want, job.ID)
		}

		for i, id := range want {
			got, err := q.TryPop(ctx, "w1")
			if err != nil {
				t.Fatalf("claim %d: %v", i, err)
			}
			if got.ID != id {
				t.Fatalf("claim %d returned a job enqueued out of turn", i)
			}
		}
	})
}

// When a job comes due must not depend on the zone its time was written in.
//
// SQLite stores a time as the text it was given and compares text. Jobs were
// stored in local time and the claim compared against UTC, so a job due a
// minute ago in +02:00 was two hours from running, and one due in a minute in
// -05:00 ran now. The zones are explicit because CI runs in UTC, where local
// time and UTC are the same text and a test relying on the machine's zone
// could not fail.
func TestWhenAJobIsDueDoesNotDependOnItsTimeZone(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		east := time.FixedZone("east", 2*60*60)
		west := time.FixedZone("west", -5*60*60)

		notYet := NewJob("work", "default", nil)
		at := time.Now().In(west).Add(time.Minute)
		notYet.ScheduledAt = &at
		if err := q.Push(notYet); err != nil {
			t.Fatal(err)
		}
		if got, err := q.TryPop(ctx, "w1"); !errors.Is(err, ErrNoJob) {
			t.Fatalf("a job due in a minute, written in -05:00, was claimed now: %v, %v", got, err)
		}

		due := NewJob("work", "default", nil)
		at = time.Now().In(east).Add(-time.Minute)
		due.ScheduledAt = &at
		due.CreatedAt = time.Now().In(east)
		if err := q.Push(due); err != nil {
			t.Fatal(err)
		}
		got, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatalf("a job due a minute ago, written in +02:00, was not claimable: %v", err)
		}
		if got.ID != due.ID {
			t.Errorf("claimed %s, want %s", got.ID, due.ID)
		}
	})
}

// lockOf reads who holds a row and how it stands.
func lockOf(t *testing.T, q *SQLQueue, id string) (status string, attempts int, lockedBy sql.NullString) {
	t.Helper()
	if err := q.db.QueryRow(q.rebind(`SELECT status, attempts, locked_by FROM tjo_jobs WHERE id = ?`), id).
		Scan(&status, &attempts, &lockedBy); err != nil {
		t.Fatal(err)
	}
	return status, attempts, lockedBy
}

// claimPast claims the one job in q as a worker whose claim then expires and
// is taken over by another, and returns both claims: the stale and the live.
func claimPast(t *testing.T, q *SQLQueue) (stale, live *Job) {
	t.Helper()
	ctx := context.Background()
	q.LockTimeout = 50 * time.Millisecond

	stale, err := q.TryPop(ctx, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)

	// The same name on purpose. Every instance has a "default-worker-1", so a
	// write fenced on the worker's name would not tell these two apart.
	live, err = q.TryPop(ctx, "worker-1")
	if err != nil {
		t.Fatalf("the expired claim was not taken over: %v", err)
	}
	if live.ID != stale.ID {
		t.Fatalf("claimed %s, want %s", live.ID, stale.ID)
	}
	return stale, live
}

// A worker that lost its claim must not be able to write the job's outcome.
//
// Complete, Fail and Park named the row by id and nothing else. A handler that
// outlived its lock had its job taken and finished by another worker, and then
// wrote over the result: a late Fail turned a completed row into 'retrying',
// and a job that had succeeded ran again.
func TestAWorkerThatLostItsClaimCannotSettleTheJob(t *testing.T) {
	late := map[string]func(q *SQLQueue, stale *Job) error{
		"Fail": func(q *SQLQueue, stale *Job) error {
			return q.Fail(context.Background(), stale, errors.New("late"))
		},
		"Complete": func(q *SQLQueue, stale *Job) error {
			return q.Complete(context.Background(), stale)
		},
		"Park": func(q *SQLQueue, stale *Job) error {
			return q.Park(context.Background(), stale, time.Now().Add(time.Hour))
		},
	}

	for name, write := range late {
		t.Run(name+" after the job was completed", func(t *testing.T) {
			eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
				if err := q.Push(NewJob("work", "default", nil)); err != nil {
					t.Fatal(err)
				}
				stale, live := claimPast(t, q)
				if err := q.Complete(context.Background(), live); err != nil {
					t.Fatal(err)
				}

				if err := write(q, stale); !errors.Is(err, ErrLeaseLost) {
					t.Errorf("the late write returned %v, want ErrLeaseLost", err)
				}
				if status, attempts, _ := lockOf(t, q, stale.ID); status != "completed" || attempts != 2 {
					t.Errorf("row is %s with %d attempts, want completed with 2: the late write changed it", status, attempts)
				}
			})
		})

		t.Run(name+" while another worker holds the job", func(t *testing.T) {
			eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
				if err := q.Push(NewJob("work", "default", nil)); err != nil {
					t.Fatal(err)
				}
				stale, live := claimPast(t, q)

				if err := write(q, stale); !errors.Is(err, ErrLeaseLost) {
					t.Errorf("the late write returned %v, want ErrLeaseLost", err)
				}
				status, attempts, lockedBy := lockOf(t, q, stale.ID)
				if status != "running" || attempts != 2 || lockedBy.String != live.lease {
					t.Errorf("row is %s, %d attempts, held by %q; want running, 2, %q: the late write overwrote an active claim",
						status, attempts, lockedBy.String, live.lease)
				}

				// And the worker that does hold it still can.
				if err := q.Complete(context.Background(), live); err != nil {
					t.Errorf("the holder could not complete its job: %v", err)
				}
			})
		})
	}
}

// Writing an outcome twice is writing it once. A worker retries a settle that
// failed, and if the first try was applied and only its answer was lost, the
// second must not apply it again: Park gives an attempt back, and giving it
// back twice would let a job outlive max_attempts.
func TestSettlingTwiceIsSettlingOnce(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		if err := q.Push(NewJob("work", "default", nil)); err != nil {
			t.Fatal(err)
		}

		// Two claims, so that there is more than one attempt to give back.
		first, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Fail(ctx, first, errors.New("once")); err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(q.rebind(`UPDATE tjo_jobs SET scheduled_at = ?`), time.Now().UTC().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		second, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}

		until := time.Now().Add(time.Hour)
		if err := q.Park(ctx, second, until); err != nil {
			t.Fatal(err)
		}
		if err := q.Park(ctx, second, until); !errors.Is(err, ErrLeaseLost) {
			t.Errorf("the repeated Park returned %v, want ErrLeaseLost", err)
		}
		if status, attempts, _ := lockOf(t, q, second.ID); status != "pending" || attempts != 1 {
			t.Errorf("row is %s with %d attempts, want pending with 1", status, attempts)
		}
	})
}

// During a rolling deploy, old and new binaries share the same tjo_jobs table:
//   - an old binary still writes 'retrying' (from Fail) or 'scheduled', which
//     the new binary must claim even between periodic sweeps;
//   - the new binary writes 'pending' for retries and parked jobs, which the
//     old binary's IN ('pending', 'retrying', 'scheduled') claim must see.
func TestRollingDeployOldAndNewBinariesCoexist(t *testing.T) {
	t.Run("new binary claims legacy rows written after sweep", func(t *testing.T) {
		eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
			ctx := context.Background()

			// Run one TryPop so q.swept is fresh and sweepIfDue will skip.
			if _, err := q.TryPop(ctx, "w1"); !errors.Is(err, ErrNoJob) {
				t.Fatalf("empty queue TryPop = %v, want ErrNoJob", err)
			}

			now := time.Now().UTC()
			past := now.Add(-time.Minute)
			insert := q.rebind(`INSERT INTO tjo_jobs
				(id, queue, type, priority, payload, status, attempts, max_attempts, scheduled_at, last_error, created_at, updated_at)
				VALUES (?, ?, 'work', ?, '{}', ?, ?, 3, ?, ?, ?, ?)`)
			if _, err := q.db.Exec(insert, "old-retrying", q.name, 2, "retrying", 1, past, "from old binary", now, now); err != nil {
				t.Fatal(err)
			}
			if _, err := q.db.Exec(insert, "old-scheduled", q.name, 1, "scheduled", 0, past, nil, now, now); err != nil {
				t.Fatal(err)
			}

			if got := q.CountByStatus(JobStatusRetrying); got != 1 {
				t.Errorf("CountByStatus(retrying) = %d, want 1", got)
			}
			if got := q.Size(); got != 2 {
				t.Errorf("Size() = %d, want 2", got)
			}

			for _, want := range []string{"old-retrying", "old-scheduled"} {
				got, err := q.TryPop(ctx, "w1")
				if err != nil {
					t.Fatalf("TryPop (want %s): %v", want, err)
				}
				if got.ID != want {
					t.Fatalf("claimed %s, want %s", got.ID, want)
				}
			}
		})
	})

	t.Run("old binary query sees retries and parked jobs written by new binary", func(t *testing.T) {
		eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
			ctx := context.Background()

			failedJob := NewJob("work", "default", nil)
			failedJob.Priority = PriorityHigh
			if err := q.Push(failedJob); err != nil {
				t.Fatal(err)
			}
			claimed, err := q.TryPop(ctx, "new-w1")
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Fail(ctx, claimed, errors.New("transient")); err != nil {
				t.Fatal(err)
			}

			parkedJob := NewJob("work", "default", nil)
			parkedJob.Priority = PriorityNormal
			if err := q.Push(parkedJob); err != nil {
				t.Fatal(err)
			}
			claimedPark, err := q.TryPop(ctx, "new-w1")
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Park(ctx, claimedPark, time.Now().UTC().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}

			if got := q.CountByStatus(JobStatusRetrying); got != 1 {
				t.Errorf("CountByStatus(retrying) = %d, want 1", got)
			}
			if got := q.CountByStatus(JobStatusPending); got != 1 {
				t.Errorf("CountByStatus(pending) = %d, want 1", got)
			}
			if got := q.Size(); got != 2 {
				t.Errorf("Size() = %d, want 2", got)
			}

			recent, err := q.Recent(ctx, JobStatusRetrying, 10)
			if err != nil {
				t.Fatalf("Recent(retrying): %v", err)
			}
			if len(recent) != 1 || recent[0].ID != failedJob.ID || recent[0].Status != JobStatusRetrying || recent[0].LastError != "transient" {
				t.Errorf("Recent(retrying) = %+v, want [%s retrying transient]", recent, failedJob.ID)
			}

			// Make both due and run the v0.16 claim SELECT.
			if _, err := q.db.Exec(q.rebind(`UPDATE tjo_jobs SET scheduled_at = ?`), time.Now().UTC().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			rows, err := q.db.QueryContext(ctx, q.rebind(
				`SELECT id FROM tjo_jobs
				 WHERE queue = ? AND status IN ('pending', 'retrying', 'scheduled')
				   AND (scheduled_at IS NULL OR scheduled_at <= ?)
				 ORDER BY priority DESC, created_at ASC`),
				q.name, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()

			var got []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got = append(got, id)
			}
			if len(got) != 2 || got[0] != failedJob.ID || got[1] != parkedJob.ID {
				t.Fatalf("v0.16 claim query saw %v, want [%s %s]", got, failedJob.ID, parkedJob.ID)
			}
		})
	})
}
