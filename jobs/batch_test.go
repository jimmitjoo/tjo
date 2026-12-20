package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A job enqueued via JobManager.EnqueueTx inside a rolled-back transaction must
// never run; one enqueued inside a committed transaction runs once, on every
// SQL database.
func TestEnqueueTxCommitsAndRollsBackAtomically(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		cfg := DefaultManagerConfig()
		cfg.DefaultWorkers = 2
		cfg.MaxQueueSize = 0
		cfg.NewQueue = func(name string) Queue {
			if name == cfg.DefaultQueue {
				return q
			}
			return NewSQLQueue(q.db, name, q.dialect)
		}
		jm := NewJobManager(cfg)

		var (
			mu   sync.Mutex
			seen []string
		)
		jm.RegisterHandlerFunc("receipt", func(_ context.Context, j *Job) error {
			orderID, _ := j.GetPayloadString("order_id")
			mu.Lock()
			seen = append(seen, orderID)
			mu.Unlock()
			return nil
		})

		// Rolled-back transaction: job must not exist or run.
		tx1, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := jm.EnqueueTx(ctx, tx1, NewJob("receipt", "default", map[string]any{"order_id": "rolled-back"})); err != nil {
			t.Fatalf("EnqueueTx rollback path: %v", err)
		}
		if err := tx1.Rollback(); err != nil {
			t.Fatal(err)
		}

		// Committed transaction: job runs exactly once.
		tx2, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := jm.EnqueueTx(ctx, tx2, NewJob("receipt", "default", map[string]any{"order_id": "committed"})); err != nil {
			t.Fatalf("EnqueueTx commit path: %v", err)
		}
		if err := tx2.Commit(); err != nil {
			t.Fatal(err)
		}

		if err := jm.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = jm.Shutdown(stopCtx)
		}()

		waitFor(t, "committed job to complete", func() bool {
			return q.CountByStatus(JobStatusCompleted) == 1
		})

		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 1 || seen[0] != "committed" {
			t.Fatalf("ran receipts = %v, want [committed]", seen)
		}
	})
}

func TestEnqueueTxFailsClosedOnMemoryQueue(t *testing.T) {
	jm := NewJobManager(DefaultManagerConfig())
	db := sqliteQueue(t).db
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	err = jm.EnqueueTx(context.Background(), tx, NewJob("receipt", "default", nil))
	if !errors.Is(err, ErrTxNotSupported) {
		t.Fatalf("EnqueueTx on MemoryQueue = %v, want ErrTxNotSupported", err)
	}
}

// Enqueuing a unique job twice while pending or running leaves one row, does
// not abort a caller's transaction, and allows a fresh enqueue once the first
// job completes or fails permanently.
func TestUniqueJobDeduplicatesWhileActiveAndAllowsReenqueueAfterTerminal(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		j1 := NewJob("reindex", "default", map[string]any{"product": 42}).WithUniqueKey("reindex:42")
		j2 := NewJob("reindex", "default", map[string]any{"product": 42}).WithUniqueKey("reindex:42")

		if err := q.Push(j1); err != nil {
			t.Fatalf("first Push: %v", err)
		}
		if j1.Deduplicated {
			t.Fatal("first Push marked Deduplicated = true")
		}
		if err := q.Push(j2); err != nil {
			t.Fatalf("second Push: %v", err)
		}
		if !j2.Deduplicated {
			t.Fatal("second Push was not deduplicated")
		}
		if got := q.Size(); got != 1 {
			t.Fatalf("Size after duplicate Push = %d, want 1", got)
		}

		// Duplicate inside a caller's SQL transaction must NOT abort the tx.
		tx, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		j3 := NewJob("reindex", "default", map[string]any{"product": 42}).WithUniqueKey("reindex:42")
		if err := q.PushTx(ctx, tx, j3); err != nil {
			_ = tx.Rollback()
			t.Fatalf("duplicate PushTx failed: %v", err)
		}
		if !j3.Deduplicated {
			_ = tx.Rollback()
			t.Fatal("duplicate PushTx was not deduplicated")
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("Commit after deduplicated PushTx failed: %v", err)
		}

		// While running, duplicate is still blocked.
		claimed, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		j4 := NewJob("reindex", "default", map[string]any{"product": 42}).WithUniqueKey("reindex:42")
		if err := q.Push(j4); err != nil {
			t.Fatalf("Push while running: %v", err)
		}
		if !j4.Deduplicated {
			t.Fatal("Push while running was not deduplicated")
		}

		// After Complete, unique_key is cleared so a new job with the same key
		// is accepted.
		if err := q.Complete(ctx, claimed); err != nil {
			t.Fatal(err)
		}
		j5 := NewJob("reindex", "default", map[string]any{"product": 42}).WithUniqueKey("reindex:42").WithMaxAttempts(1)
		if err := q.Push(j5); err != nil {
			t.Fatalf("Push after Complete: %v", err)
		}
		if j5.Deduplicated {
			t.Fatal("Push after Complete was wrongly deduplicated")
		}

		// After permanent Fail, unique_key is cleared too.
		claimed2, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Fail(ctx, claimed2, errors.New("boom")); err != nil {
			t.Fatal(err)
		}
		j6 := NewJob("reindex", "default", map[string]any{"product": 42}).WithUniqueKey("reindex:42")
		if err := q.Push(j6); err != nil {
			t.Fatalf("Push after permanent Fail: %v", err)
		}
		if j6.Deduplicated {
			t.Fatal("Push after permanent Fail was wrongly deduplicated")
		}
	})
}

// A batch of N jobs processed concurrently by multiple workers updates progress
// accurately and fires Then and Finally (both in-process callbacks and durable
// callback jobs) exactly once.
func TestBatchFiresThenAndFinallyExactlyOnceUnderConcurrency(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		const n = 20
		var (
			processed     atomic.Int32
			thenCalls     atomic.Int32
			catchCalls    atomic.Int32
			finallyCalls  atomic.Int32
			thenJobRan    atomic.Int32
			finallyJobRan atomic.Int32
		)

		proc := NewJobProcessor(DefaultRetryConfig())
		proc.RegisterHandlerFunc("export", func(_ context.Context, _ *Job) error {
			processed.Add(1)
			return nil
		})
		proc.RegisterHandlerFunc("export.then", func(_ context.Context, _ *Job) error {
			thenJobRan.Add(1)
			return nil
		})
		proc.RegisterHandlerFunc("export.finally", func(_ context.Context, _ *Job) error {
			finallyJobRan.Add(1)
			return nil
		})

		var batchJobs []*Job
		for i := 0; i < n; i++ {
			batchJobs = append(batchJobs, NewJob("export", "default", map[string]any{"i": i}))
		}

		batch, err := batches.New("nightly-export").
			Add(batchJobs...).
			Then(func(_ context.Context, b *Batch) error {
				thenCalls.Add(1)
				return nil
			}).
			Catch(func(_ context.Context, _ *Batch, _ error) error {
				catchCalls.Add(1)
				return nil
			}).
			Finally(func(_ context.Context, b *Batch) error {
				finallyCalls.Add(1)
				return nil
			}).
			ThenJob(NewJob("export.then", "default", nil)).
			FinallyJob(NewJob("export.finally", "default", nil)).
			Dispatch(ctx)
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}

		workers := make([]*Worker, 4)
		for i := range workers {
			w := NewWorker(fmt.Sprintf("batch-w-%d", i), q, proc)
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

		waitFor(t, "batch and durable callback jobs to finish", func() bool {
			return processed.Load() == n &&
				finallyCalls.Load() == 1 &&
				thenJobRan.Load() == 1 &&
				finallyJobRan.Load() == 1
		})

		if got := thenCalls.Load(); got != 1 {
			t.Errorf("Then fired %d times, want 1", got)
		}
		if got := catchCalls.Load(); got != 0 {
			t.Errorf("Catch fired %d times, want 0", got)
		}
		if got := finallyCalls.Load(); got != 1 {
			t.Errorf("Finally fired %d times, want 1", got)
		}

		final, err := batches.Find(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.Status != BatchStatusCompleted || final.PendingJobs != 0 || final.FailedJobs != 0 || final.Progress() != 100 || final.FinishedAt == nil {
			t.Fatalf("final batch = %+v", final)
		}
	})
}

// When multiple jobs in a batch fail permanently, Catch fires once on the first
// failure, Then never fires, and Finally fires once when all jobs settle.
func TestBatchFiresCatchOnceAndSkipsThenOnFailure(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		var (
			thenCalls    atomic.Int32
			catchCalls   atomic.Int32
			finallyCalls atomic.Int32
		)

		proc := NewJobProcessor(RetryConfig{MaxAttempts: 1})
		proc.RegisterHandlerFunc("ok", func(context.Context, *Job) error { return nil })
		proc.RegisterHandlerFunc("fail", func(context.Context, *Job) error { return errors.New("bad row") })

		batch, err := batches.New("partial-fail").
			Add(
				NewJob("ok", "default", nil).WithMaxAttempts(1),
				NewJob("fail", "default", nil).WithMaxAttempts(1),
				NewJob("fail", "default", nil).WithMaxAttempts(1),
				NewJob("ok", "default", nil).WithMaxAttempts(1),
			).
			Then(func(context.Context, *Batch) error { thenCalls.Add(1); return nil }).
			Catch(func(context.Context, *Batch, error) error { catchCalls.Add(1); return nil }).
			Finally(func(context.Context, *Batch) error { finallyCalls.Add(1); return nil }).
			Dispatch(ctx)
		if err != nil {
			t.Fatal(err)
		}

		workers := make([]*Worker, 4)
		for i := range workers {
			w := NewWorker(fmt.Sprintf("fail-w-%d", i), q, proc)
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

		waitFor(t, "failed batch to finish", func() bool {
			return finallyCalls.Load() == 1
		})

		if got := catchCalls.Load(); got != 1 {
			t.Errorf("Catch fired %d times across 2 failing jobs, want 1", got)
		}
		if got := thenCalls.Load(); got != 0 {
			t.Errorf("Then fired %d times on a failed batch, want 0", got)
		}

		final, err := batches.Find(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.Status != BatchStatusFailed || final.FailedJobs != 2 || final.PendingJobs != 0 || final.CompletedJobs() != 2 {
			t.Fatalf("final batch = %+v", final)
		}
	})
}

// Upgrading a pre-v0.19 tjo_jobs table (without unique_key, unique_key_orig or
// batch_id columns) via Migrate adds all columns and indexes without losing
// existing rows, on SQLite, Postgres, MySQL and MariaDB.
func TestMigrateUpgradesLegacyJobsTableWithUniqueKeyAndBatchID(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		// Replace tjo_jobs with the v0.18 schema (no unique_key or batch_id).
		if _, err := q.db.Exec(`DROP TABLE IF EXISTS tjo_jobs`); err != nil {
			t.Fatal(err)
		}
		var legacyDDL string
		switch q.dialect {
		case DialectPostgres:
			legacyDDL = `CREATE TABLE tjo_jobs (
				id TEXT PRIMARY KEY,
				queue TEXT NOT NULL,
				type TEXT NOT NULL,
				priority INTEGER NOT NULL DEFAULT 0,
				payload TEXT NOT NULL,
				status TEXT NOT NULL,
				attempts INTEGER NOT NULL DEFAULT 0,
				max_attempts INTEGER NOT NULL DEFAULT 3,
				scheduled_at TIMESTAMPTZ,
				locked_at TIMESTAMPTZ,
				locked_by TEXT,
				last_error TEXT,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL
			)`
		case DialectMySQL:
			legacyDDL = `CREATE TABLE tjo_jobs (
				id VARCHAR(191) PRIMARY KEY,
				queue VARCHAR(191) NOT NULL,
				type VARCHAR(191) NOT NULL,
				priority INT NOT NULL DEFAULT 0,
				payload TEXT NOT NULL,
				status VARCHAR(32) NOT NULL,
				attempts INT NOT NULL DEFAULT 0,
				max_attempts INT NOT NULL DEFAULT 3,
				scheduled_at DATETIME(6) NULL,
				locked_at DATETIME(6) NULL,
				locked_by VARCHAR(191) NULL,
				last_error TEXT NULL,
				created_at DATETIME(6) NOT NULL,
				updated_at DATETIME(6) NOT NULL
			)`
		default:
			legacyDDL = `CREATE TABLE tjo_jobs (
				id TEXT PRIMARY KEY,
				queue TEXT NOT NULL,
				type TEXT NOT NULL,
				priority INTEGER NOT NULL DEFAULT 0,
				payload TEXT NOT NULL,
				status TEXT NOT NULL,
				attempts INTEGER NOT NULL DEFAULT 0,
				max_attempts INTEGER NOT NULL DEFAULT 3,
				scheduled_at DATETIME,
				locked_at DATETIME,
				locked_by TEXT,
				last_error TEXT,
				created_at DATETIME NOT NULL,
				updated_at DATETIME NOT NULL
			)`
		}
		if _, err := q.db.Exec(legacyDDL); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if _, err := q.db.Exec(q.rebind(
			`INSERT INTO tjo_jobs (id, queue, type, priority, payload, status, attempts, max_attempts, created_at, updated_at)
			 VALUES ('legacy-1', 'default', 'old', 0, '{}', 'pending', 0, 3, ?, ?)`), now, now); err != nil {
			t.Fatal(err)
		}

		if err := q.Migrate(ctx); err != nil {
			t.Fatalf("Migrate on legacy table: %v", err)
		}

		// Legacy row survives and new unique job works.
		j := NewJob("reindex", "default", nil).WithUniqueKey("k1")
		if err := q.Push(j); err != nil {
			t.Fatalf("Push unique after upgrade: %v", err)
		}
		if got := q.Size(); got != 2 {
			t.Fatalf("Size = %d, want 2 (legacy + unique)", got)
		}

		// So does a job with a tenant (#171), and the legacy row has none.
		if err := q.Push(NewJob("reindex", "default", nil).WithTenant("org_1")); err != nil {
			t.Fatalf("Push with a tenant after upgrade: %v", err)
		}
		tenants := map[string]string{}
		for range 3 {
			got, err := q.TryPop(ctx, "w")
			if err != nil {
				t.Fatal(err)
			}
			tenants[got.ID] = got.Tenant
			if err := q.Complete(ctx, got); err != nil {
				t.Fatal(err)
			}
		}
		if tenants["legacy-1"] != "" || len(tenants) != 3 {
			t.Errorf("tenants after upgrade: %v", tenants)
		}
		n := 0
		for _, v := range tenants {
			if v == "org_1" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("tenants after upgrade: %v", tenants)
		}

		// Verify old-binary insert (omitting unique_key & batch_id) still works for
		// rolling deploys / reverts.
		if _, err := q.db.Exec(q.rebind(
			`INSERT INTO tjo_jobs (id, queue, type, priority, payload, status, attempts, max_attempts, created_at, updated_at)
			 VALUES ('old-bin-1', 'default', 'old', 0, '{}', 'pending', 0, 3, ?, ?)`), now, now); err != nil {
			t.Fatalf("old-binary INSERT failed on upgraded table: %v", err)
		}
	})
}

// A slow in-process Catch callback (longer than the caller's settle ctx) must
// run with its own context and must never leave pending_jobs stuck >= 1.
func TestBatchSlowCatchDoesNotCancelOrStickBatch(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		var (
			catchCtxErr  atomic.Value
			finallyCalls atomic.Int32
		)
		batch, err := batches.New("slow-catch").
			Add(NewJob("fail", "default", nil).WithMaxAttempts(1)).
			Catch(func(cbCtx context.Context, _ *Batch, _ error) error {
				time.Sleep(150 * time.Millisecond)
				if cbCtx.Err() != nil {
					catchCtxErr.Store(cbCtx.Err())
				}
				return nil
			}).
			Finally(func(cbCtx context.Context, _ *Batch) error {
				if cbCtx.Err() == nil {
					finallyCalls.Add(1)
				}
				return nil
			}).
			Dispatch(ctx)
		if err != nil {
			t.Fatal(err)
		}

		claimed, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}

		// Pass a short settle context (shorter than the 150ms Catch sleep).
		settleCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if err := q.Fail(settleCtx, claimed, errors.New("boom")); err != nil {
			t.Fatalf("Fail: %v", err)
		}

		if v := catchCtxErr.Load(); v != nil {
			t.Errorf("Catch callback context was cancelled by settle timeout: %v", v)
		}
		if got := finallyCalls.Load(); got != 1 {
			t.Errorf("Finally calls = %d, want 1", got)
		}
		final, err := batches.Find(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.PendingJobs != 0 || final.Status != BatchStatusFailed || final.FinishedAt == nil {
			t.Fatalf("batch stuck after slow Catch: %+v", final)
		}
	})
}

// Retrying a failed unique job from ops must restore its unique_key so a
// duplicate cannot be enqueued beside it. Retrying a failed batch job while the
// batch is unfinished must re-increment pending_jobs (and decrement failed_jobs)
// so the batch does not finish early; retrying a job whose batch has already
// finished must be refused.
func TestRetryRestoresUniqueKeyAndUpdatesBatchCounters(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		// 1. Unique job fails permanently, then is retried from ops.
		uj := NewJob("reindex", "default", nil).WithUniqueKey("retry-uniq:1").WithMaxAttempts(1)
		if err := q.Push(uj); err != nil {
			t.Fatal(err)
		}
		claimed, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Fail(ctx, claimed, errors.New("temp outage")); err != nil {
			t.Fatal(err)
		}
		if err := q.Retry(ctx, claimed.ID); err != nil {
			t.Fatalf("Retry unique job: %v", err)
		}
		// While the retried job is pending again, a duplicate must be deduplicated.
		dup := NewJob("reindex", "default", nil).WithUniqueKey("retry-uniq:1")
		if err := q.Push(dup); err != nil {
			t.Fatalf("Push duplicate after Retry: %v", err)
		}
		if !dup.Deduplicated {
			t.Fatalf("duplicate enqueued beside retried unique job was NOT deduplicated")
		}
		// Drain the retried unique job so the queue is clean for part 2.
		retried, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Complete(ctx, retried); err != nil {
			t.Fatal(err)
		}

		// 2. Batch with 3 jobs: j1 fails permanently while j2 and j3 are still pending.
		var finallyCalls atomic.Int32
		batch, err := batches.New("retry-batch").
			Add(
				NewJob("step", "default", map[string]any{"n": 1}).WithMaxAttempts(1),
				NewJob("step", "default", map[string]any{"n": 2}).WithMaxAttempts(1),
				NewJob("step", "default", map[string]any{"n": 3}).WithMaxAttempts(1),
			).
			Finally(func(context.Context, *Batch) error { finallyCalls.Add(1); return nil }).
			Dispatch(ctx)
		if err != nil {
			t.Fatal(err)
		}

		j1, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Fail(ctx, j1, errors.New("flaky")); err != nil {
			t.Fatal(err)
		}

		// Operator retries j1 while batch still has pending_jobs = 2.
		if err := q.Retry(ctx, j1.ID); err != nil {
			t.Fatalf("Retry unfinished batch job: %v", err)
		}
		mid, err := batches.Find(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if mid.PendingJobs != 3 || mid.FailedJobs != 0 {
			t.Fatalf("after Retry: pending=%d failed=%d, want pending=3 failed=0", mid.PendingJobs, mid.FailedJobs)
		}

		// Completing 2 jobs must NOT finish the batch early!
		for i := 0; i < 2; i++ {
			j, err := q.TryPop(ctx, "w1")
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Complete(ctx, j); err != nil {
				t.Fatal(err)
			}
		}
		if got := finallyCalls.Load(); got != 0 {
			t.Fatalf("Finally fired early while 1 job was still pending")
		}
		// Completing the 3rd job finishes the batch cleanly.
		j3, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Complete(ctx, j3); err != nil {
			t.Fatal(err)
		}
		if got := finallyCalls.Load(); got != 1 {
			t.Fatalf("Finally calls = %d, want 1", got)
		}

		// 3. Retrying a failed job whose batch is already finished must error.
		batch2, err := batches.New("finished-batch").
			Add(NewJob("step", "default", nil).WithMaxAttempts(1)).
			Dispatch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		jf, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Fail(ctx, jf, errors.New("dead")); err != nil {
			t.Fatal(err)
		}
		b2, err := batches.Find(ctx, batch2.ID)
		if err != nil || b2.FinishedAt == nil {
			t.Fatalf("expected batch2 finished: %+v, err=%v", b2, err)
		}
		if err := q.Retry(ctx, jf.ID); err == nil {
			t.Fatalf("Retry of job in already-finished batch succeeded, want error")
		}
	})
}

// During a rolling deploy, an older binary marks a unique job completed or
// failed without clearing unique_key. A fresh enqueue with the same unique key
// must still succeed (immediately via partial unique index on Postgres/SQLite,
// and after sweep on MySQL/MariaDB).
func TestRollingDeployOldBinaryTerminalUniqueKeyIsCleared(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		j1 := NewJob("sync", "default", nil).WithUniqueKey("rolling:1")
		if err := q.Push(j1); err != nil {
			t.Fatal(err)
		}
		// Simulate an old v0.18 binary completing the row without touching unique_key.
		if _, err := q.db.Exec(q.rebind(
			`UPDATE tjo_jobs SET status = 'completed', locked_at = NULL, locked_by = NULL WHERE id = ?`), j1.ID); err != nil {
			t.Fatal(err)
		}

		if err := q.sweep(ctx, q.clock()); err != nil {
			t.Fatalf("sweep: %v", err)
		}

		j2 := NewJob("sync", "default", nil).WithUniqueKey("rolling:1")
		if err := q.Push(j2); err != nil {
			t.Fatalf("Push after old-binary complete: %v", err)
		}
		if j2.Deduplicated {
			t.Fatalf("fresh job after old-binary terminal row was wrongly deduplicated")
		}
	})
}

// DispatchTx must respect each job's Queue, leave zero rows on rollback, and
// refuse in-process callbacks so rolled-back transactions never leak hooks.
func TestBatchDispatchTxRespectsJobQueueAndRollback(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		// 1. DispatchTx rollback leaves no batch row, no job rows, and no hooks.
		tx1, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		rolledBatch, err := batches.New("rolled-back").
			Add(NewJob("work", "emails", nil)).
			FinallyJob(NewJob("done", "emails", nil)).
			DispatchTx(ctx, tx1)
		if err != nil {
			_ = tx1.Rollback()
			t.Fatalf("DispatchTx: %v", err)
		}
		if err := tx1.Rollback(); err != nil {
			t.Fatal(err)
		}
		if _, err := batches.Find(ctx, rolledBatch.ID); !errors.Is(err, ErrBatchNotFound) {
			t.Fatalf("rolled-back batch still found: %v", err)
		}
		emailsQ := NewSQLQueue(q.db, "emails", q.dialect)
		if got := emailsQ.Size(); got != 0 {
			t.Fatalf("emails queue size after rollback = %d, want 0", got)
		}

		// 2. DispatchTx commits jobs onto their specified non-default queue.
		tx2, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := batches.New("custom-queue").
			Add(NewJob("mail", "emails", nil), NewJob("default-work", "", nil)).
			DispatchTx(ctx, tx2); err != nil {
			_ = tx2.Rollback()
			t.Fatalf("DispatchTx commit path: %v", err)
		}
		if err := tx2.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := emailsQ.Size(); got != 1 {
			t.Errorf("emails queue size = %d, want 1 (DispatchTx ignored job.Queue)", got)
		}
		if got := q.Size(); got != 1 {
			t.Errorf("default queue size = %d, want 1", got)
		}

		// 3. In-process hooks on DispatchTx must fail closed so rolled-back txs cannot leak.
		tx3, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx3.Rollback()
		_, err = batches.New("leaky").
			Add(NewJob("work", "default", nil)).
			Finally(func(context.Context, *Batch) error { return nil }).
			DispatchTx(ctx, tx3)
		if err == nil {
			t.Fatalf("DispatchTx with in-process callback succeeded, want error to prevent hook leak on rollback")
		}
		batches.hooksMu.RLock()
		hookCount := len(batches.hooks)
		batches.hooksMu.RUnlock()
		if hookCount != 0 {
			t.Fatalf("hooks map has %d leaked entries, want 0", hookCount)
		}
	})
}

// Long unique keys (> 191 bytes) with the same prefix must NOT truncate and
// collide on MySQL/MariaDB, and a duplicate primary key ID must return an error
// rather than reporting Deduplicated.
func TestUniqueJobLongKeysAndDuplicatePK(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		b := make([]byte, 200)
		for i := range b {
			b[i] = 'a'
		}
		prefix := string(b)

		j1 := NewJob("sync", "default", nil).WithUniqueKey(prefix + "-one")
		j2 := NewJob("sync", "default", nil).WithUniqueKey(prefix + "-two")
		j1Dup := NewJob("sync", "default", nil).WithUniqueKey(prefix + "-one")

		if err := q.Push(j1); err != nil {
			t.Fatalf("Push long key 1: %v", err)
		}
		if err := q.Push(j2); err != nil {
			t.Fatalf("Push long key 2: %v", err)
		}
		if j2.Deduplicated {
			t.Fatalf("distinct long keys > 191 chars falsely deduplicated each other")
		}
		if err := q.Push(j1Dup); err != nil {
			t.Fatalf("Push duplicate long key 1: %v", err)
		}
		if !j1Dup.Deduplicated {
			t.Fatalf("identical long key > 191 chars was not deduplicated")
		}

		// Duplicate primary key ID with a distinct unique key must error, not report Deduplicated.
		pkDup := NewJob("sync", "default", nil).WithUniqueKey("distinct-key")
		pkDup.ID = j1.ID
		if err := q.Push(pkDup); err == nil {
			t.Fatalf("duplicate primary key reported nil (Deduplicated=%v), want error", pkDup.Deduplicated)
		} else if q.dialect == DialectMySQL && !strings.Contains(err.Error(), "duplicate job id") {
			t.Fatalf("duplicate primary key: err = %v, want duplicate job id", err)
		}

		// The same against a job that has no unique key, whose
		// unique_key_orig is NULL.
		plain := NewJob("sync", "default", nil)
		if err := q.Push(plain); err != nil {
			t.Fatalf("Push plain: %v", err)
		}
		pkDupPlain := NewJob("sync", "default", nil).WithUniqueKey("another-key")
		pkDupPlain.ID = plain.ID
		if err := q.Push(pkDupPlain); err == nil {
			t.Fatalf("duplicate primary key of a keyless job reported nil (Deduplicated=%v), want error", pkDupPlain.Deduplicated)
		} else if q.dialect == DialectMySQL && !strings.Contains(err.Error(), "duplicate job id") {
			t.Fatalf("duplicate primary key of a keyless job: err = %v, want duplicate job id", err)
		}
	})
}

// Two open transactions racing on the same unique key must serialize cleanly:
// when tx1 commits, tx2 deduplicates without aborting; when tx1 rolls back,
// tx2 inserts its row.
func TestUniqueJobTwoOpenTransactionsRacing(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		// Case 1: tx1 commits -> tx2 sees Deduplicated = true and commits cleanly.
		tx1, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		j1 := NewJob("race", "default", nil).WithUniqueKey("tx-race:commit")
		if err := q.PushTx(ctx, tx1, j1); err != nil {
			_ = tx1.Rollback()
			t.Fatal(err)
		}

		var (
			wg  sync.WaitGroup
			j2  = NewJob("race", "default", nil).WithUniqueKey("tx-race:commit")
			er2 error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx2, err := q.db.BeginTx(ctx, nil)
			if err != nil {
				er2 = err
				return
			}
			if err := q.PushTx(ctx, tx2, j2); err != nil {
				_ = tx2.Rollback()
				er2 = err
				return
			}
			er2 = tx2.Commit()
		}()

		time.Sleep(30 * time.Millisecond)
		if err := tx1.Commit(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if er2 != nil {
			t.Fatalf("tx2 failed after tx1 commit: %v", er2)
		}
		if !j2.Deduplicated {
			t.Fatalf("tx2 was not deduplicated after tx1 committed")
		}

		// Case 2: tx3 rolls back -> tx4 inserts its row.
		tx3, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		j3 := NewJob("race", "default", nil).WithUniqueKey("tx-race:rollback")
		if err := q.PushTx(ctx, tx3, j3); err != nil {
			_ = tx3.Rollback()
			t.Fatal(err)
		}

		var (
			j4  = NewJob("race", "default", nil).WithUniqueKey("tx-race:rollback")
			er4 error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx4, err := q.db.BeginTx(ctx, nil)
			if err != nil {
				er4 = err
				return
			}
			if err := q.PushTx(ctx, tx4, j4); err != nil {
				_ = tx4.Rollback()
				er4 = err
				return
			}
			er4 = tx4.Commit()
		}()

		time.Sleep(30 * time.Millisecond)
		if err := tx3.Rollback(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if er4 != nil {
			t.Fatalf("tx4 failed after tx3 rollback: %v", er4)
		}
		if j4.Deduplicated {
			t.Fatalf("tx4 was wrongly deduplicated after tx3 rolled back")
		}
	})
}

// A batch job abandoned on its last attempt and recovered by sweep must fail
// permanently, update batch counters, and fire Catch and Finally.
func TestBatchAbandonedJobSweptUpdatesBatchAndFiresCatch(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		q.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
		batches.now = q.now
		q.LockTimeout = time.Minute

		var catchCalls, finallyCalls atomic.Int32
		batch, err := batches.New("abandoned-batch").
			Add(NewJob("die", "default", nil).WithMaxAttempts(1)).
			Catch(func(context.Context, *Batch, error) error { catchCalls.Add(1); return nil }).
			Finally(func(context.Context, *Batch) error { finallyCalls.Add(1); return nil }).
			CatchJob(NewJob("abandoned.catch", "default", nil)).
			FinallyJob(NewJob("abandoned.finally", "default", nil)).
			Dispatch(ctx)
		if err != nil {
			t.Fatal(err)
		}

		// Worker claims the job and vanishes without extending or settling.
		if _, err := q.TryPop(ctx, "dead-worker"); err != nil {
			t.Fatal(err)
		}

		// Advance clock past LockTimeout and trigger sweep via another worker's poll.
		clockMu.Lock()
		now = now.Add(2 * time.Minute)
		clockMu.Unlock()

		// Sweep fails the abandoned job and pushes CatchJob + FinallyJob atomically.
		j1, err := q.TryPop(ctx, "live-worker")
		if err != nil {
			t.Fatalf("expected durable callback job after sweep, got err=%v", err)
		}
		j2, err := q.TryPop(ctx, "live-worker")
		if err != nil {
			t.Fatalf("expected second durable callback job after sweep, got err=%v", err)
		}
		gotTypes := map[string]bool{j1.Type: true, j2.Type: true}
		if !gotTypes["abandoned.catch"] || !gotTypes["abandoned.finally"] {
			t.Fatalf("durable callbacks = %v, want abandoned.catch and abandoned.finally", gotTypes)
		}

		if got := catchCalls.Load(); got != 1 {
			t.Errorf("Catch calls = %d, want 1", got)
		}
		if got := finallyCalls.Load(); got != 1 {
			t.Errorf("Finally calls = %d, want 1", got)
		}
		final, err := batches.Find(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.Status != BatchStatusFailed || final.FailedJobs != 1 || final.PendingJobs != 0 || final.FinishedAt == nil {
			t.Fatalf("final batch = %+v", final)
		}
	})
}

// A lost ack right after a batch settlement transaction commits must cause the
// retry to observe ErrLeaseLost without decrementing pending_jobs a second time
// or finishing the batch early.
func TestBatchLostAckDuringSettleDoesNotDoubleCount(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		batch, err := batches.New("lost-ack").
			Add(
				NewJob("step", "default", map[string]any{"n": 1}),
				NewJob("step", "default", map[string]any{"n": 2}),
			).
			ThenJob(NewJob("lost-ack.then", "default", nil)).
			Dispatch(ctx)
		if err != nil {
			t.Fatal(err)
		}

		j1, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}

		// Simulate a lost network ack right after the DB commit on the first try.
		var injected atomic.Bool
		q.afterBatchCommit = func(string) error {
			if injected.CompareAndSwap(false, true) {
				return errors.New("connection reset by peer")
			}
			return nil
		}
		defer func() { q.afterBatchCommit = nil }()

		err = q.Complete(ctx, j1)
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("Complete after lost ack = %v, want wrapped ErrLeaseLost", err)
		}

		// Batch must have pending_jobs = 1 (NOT 0!) and must NOT have finished early.
		mid, err := batches.Find(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if mid.PendingJobs != 1 || mid.FinishedAt != nil || mid.Status != BatchStatusRunning {
			t.Fatalf("batch double-counted on lost ack: %+v", mid)
		}

		// Second job completes cleanly and finishes the batch with ThenJob.
		j2, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Complete(ctx, j2); err != nil {
			t.Fatalf("Complete second job: %v", err)
		}
		final, err := batches.Find(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.PendingJobs != 0 || final.Status != BatchStatusCompleted || final.FinishedAt == nil {
			t.Fatalf("final batch = %+v", final)
		}
		cb, err := q.TryPop(ctx, "w1")
		if err != nil || cb.Type != "lost-ack.then" {
			t.Fatalf("expected durable ThenJob, got job=%+v err=%v", cb, err)
		}
	})
}

// Durable callback jobs (ThenJob, CatchJob, FinallyJob) must be inserted in the
// SAME transaction as the batch claim: if PushTx fails, the claim rolls back
// instead of committing finished_at without the callback, and a retry commits
// both atomically.
func TestBatchDurableCallbackPushedAtomicallyWithClaim(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		batches := NewBatches(q.db, q.dialect, q)
		if err := batches.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = q.db.Exec("DELETE FROM tjo_job_batches") })

		batch, err := batches.New("atomic-durable").
			Add(NewJob("step", "default", nil)).
			ThenJob(NewJob("atomic.then", "default", nil)).
			FinallyJob(NewJob("atomic.finally", "default", nil)).
			Dispatch(ctx)
		if err != nil {
			t.Fatal(err)
		}

		j1, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}

		// Fail the first attempt to push ThenJob inside settleInTx; the whole
		// transaction must roll back and the automatic retry must commit both
		// finished_at and the durable callback jobs together.
		var attempts atomic.Int32
		batches.beforeCallbackPushTx = func(kind string, _ *Job) error {
			if kind == "then" && attempts.Add(1) == 1 {
				return errors.New("transient push failure")
			}
			return nil
		}
		defer func() { batches.beforeCallbackPushTx = nil }()

		if err := q.Complete(ctx, j1); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("ThenJob push attempts = %d, want 2 (rollback + retry)", got)
		}

		final, err := batches.Find(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.Status != BatchStatusCompleted || final.PendingJobs != 0 || final.FinishedAt == nil {
			t.Fatalf("final batch = %+v", final)
		}

		cb1, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatalf("first durable callback missing: %v", err)
		}
		cb2, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatalf("second durable callback missing: %v", err)
		}
		got := map[string]bool{cb1.Type: true, cb2.Type: true}
		if !got["atomic.then"] || !got["atomic.finally"] {
			t.Fatalf("durable callbacks = %v, want atomic.then and atomic.finally", got)
		}
	})
}
