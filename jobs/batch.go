package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/tenant"
)

// ErrBatchNotFound is returned by Batches.Find when no batch has the given ID.
var ErrBatchNotFound = errors.New("jobs: batch not found")

// ErrInProcessCallbacksWithTx is returned by BatchBuilder.DispatchTx when
// in-process Then, Catch or Finally closures are attached. Because sql.Tx has
// no rollback hook, in-process closures would leak if the caller rolled back.
// Use durable ThenJob, CatchJob and FinallyJob with DispatchTx, or call
// Dispatch when the batch owns its transaction.
var ErrInProcessCallbacksWithTx = errors.New("jobs: in-process Then/Catch/Finally callbacks cannot be used with DispatchTx; use ThenJob/CatchJob/FinallyJob or Dispatch")

// BatchStatus describes the lifecycle state of a job batch.
type BatchStatus string

const (
	BatchStatusRunning   BatchStatus = "running"
	BatchStatusCompleted BatchStatus = "completed"
	BatchStatusFailed    BatchStatus = "failed"
	BatchStatusCancelled BatchStatus = "cancelled"
)

// Batch is a group of related jobs tracked together for progress and completion
// callbacks.
type Batch struct {
	ID          string
	Name        string
	TotalJobs   int
	PendingJobs int
	FailedJobs  int
	Status      BatchStatus
	CancelledAt *time.Time
	FinishedAt  *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// ProcessedJobs returns how many jobs in the batch have reached a terminal
// state (completed or permanently failed).
func (b Batch) ProcessedJobs() int {
	n := b.TotalJobs - b.PendingJobs
	if n < 0 {
		return 0
	}
	return n
}

// CompletedJobs returns how many jobs in the batch finished without error.
func (b Batch) CompletedJobs() int {
	n := b.ProcessedJobs() - b.FailedJobs
	if n < 0 {
		return 0
	}
	return n
}

// Progress returns completion percentage from 0 to 100.
func (b Batch) Progress() int {
	if b.TotalJobs <= 0 {
		return 100
	}
	p := (b.ProcessedJobs() * 100) / b.TotalJobs
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

// BatchCallback runs when a batch finishes (Then or Finally).
type BatchCallback func(ctx context.Context, batch *Batch) error

// BatchCatchCallback runs once when the first job in a batch fails permanently.
type BatchCatchCallback func(ctx context.Context, batch *Batch, err error) error

type batchHooks struct {
	tenant    string // the dispatch's, for the callbacks' context (#171)
	thenFn    BatchCallback
	catchFn   BatchCatchCallback
	finallyFn BatchCallback

	mu        sync.Mutex
	catchDone chan struct{}
}

type durableCallbackJob struct {
	Type        string                 `json:"type"`
	Queue       string                 `json:"queue"`
	Priority    Priority               `json:"priority"`
	Payload     map[string]interface{} `json:"payload,omitempty"`
	MaxAttempts int                    `json:"max_attempts"`
	UniqueKey   string                 `json:"unique_key,omitempty"`
	Tenant      string                 `json:"tenant,omitempty"`
}

func encodeCallbackJob(j *Job) (sql.NullString, error) {
	if j == nil {
		return sql.NullString{}, nil
	}
	maxAtt := j.MaxAttempts
	if maxAtt <= 0 {
		maxAtt = 3
	}
	b, err := json.Marshal(durableCallbackJob{
		Type:        j.Type,
		Queue:       j.Queue,
		Priority:    j.Priority,
		Payload:     j.Payload,
		MaxAttempts: maxAtt,
		UniqueKey:   j.UniqueKey,
		Tenant:      j.Tenant,
	})
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

func decodeCallbackJob(raw sql.NullString, defaultQueue string) (*Job, error) {
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	var dc durableCallbackJob
	if err := json.Unmarshal([]byte(raw.String), &dc); err != nil {
		return nil, err
	}
	q := dc.Queue
	if q == "" {
		q = defaultQueue
	}
	j := NewJob(dc.Type, q, dc.Payload).WithPriority(dc.Priority).WithMaxAttempts(dc.MaxAttempts)
	if dc.UniqueKey != "" {
		j.WithUniqueKey(dc.UniqueKey)
	}
	j.Tenant = dc.Tenant
	return j, nil
}

// Batches manages job batches backed by tjo_job_batches in the same SQL
// database as SQLQueue.
type Batches struct {
	db      *sql.DB
	dialect Dialect
	queue   *SQLQueue
	now     func() time.Time

	hooksMu sync.RWMutex
	hooks   map[string]*batchHooks

	// beforeCallbackPushTx is a test hook invoked inside settleInTx right
	// before PushTx enqueues a durable callback job.
	beforeCallbackPushTx func(kind string, job *Job) error
}

// NewBatches creates a batch store wired to db and queue. Call Migrate once
// before use, and attach it to any SQLQueue via queue.SetBatches(batches).
func NewBatches(db *sql.DB, dialect Dialect, queue *SQLQueue) *Batches {
	b := &Batches{
		db:      db,
		dialect: dialect,
		queue:   queue,
		hooks:   make(map[string]*batchHooks),
	}
	if queue != nil {
		queue.SetBatches(b)
	}
	return b
}

func (b *Batches) queueFor(name string) *SQLQueue {
	if name == "" || name == b.queue.Name() {
		return b.queue
	}
	return NewSQLQueue(b.db, name, b.dialect)
}

func (b *Batches) clock() time.Time {
	if b.now != nil {
		return b.now().UTC()
	}
	return time.Now().UTC()
}

func (b *Batches) rebind(query string) string { return rebind(b.dialect, query) }

const batchesCreatedIndex = "tjo_job_batches_created"

// Migrate creates tjo_job_batches and its index if they do not already exist.
func (b *Batches) Migrate(ctx context.Context) error {
	key, collation, err := keyType(ctx, b.db, b.dialect)
	if err != nil {
		return err
	}
	var table string
	switch b.dialect {
	case DialectPostgres:
		table = `CREATE TABLE IF NOT EXISTS tjo_job_batches (
			id           TEXT PRIMARY KEY,
			name         TEXT NOT NULL,
			total_jobs   INTEGER NOT NULL,
			pending_jobs INTEGER NOT NULL,
			failed_jobs  INTEGER NOT NULL DEFAULT 0,
			status       TEXT NOT NULL,
			catch_fired  INTEGER NOT NULL DEFAULT 0,
			then_job     TEXT,
			catch_job    TEXT,
			finally_job  TEXT,
			cancelled_at TIMESTAMPTZ,
			finished_at  TIMESTAMPTZ,
			created_at   TIMESTAMPTZ NOT NULL,
			updated_at   TIMESTAMPTZ NOT NULL
		)`
	case DialectMySQL:
		table = `CREATE TABLE IF NOT EXISTS tjo_job_batches (
			id           ` + key + ` PRIMARY KEY,
			name         ` + key + ` NOT NULL,
			total_jobs   INT NOT NULL,
			pending_jobs INT NOT NULL,
			failed_jobs  INT NOT NULL DEFAULT 0,
			status       VARCHAR(32) NOT NULL,
			catch_fired  INT NOT NULL DEFAULT 0,
			then_job     ` + mysqlLong + ` NULL,
			catch_job    ` + mysqlLong + ` NULL,
			finally_job  ` + mysqlLong + ` NULL,
			cancelled_at DATETIME(6) NULL,
			finished_at  DATETIME(6) NULL,
			created_at   DATETIME(6) NOT NULL,
			updated_at   DATETIME(6) NOT NULL
		)`
	default:
		table = `CREATE TABLE IF NOT EXISTS tjo_job_batches (
			id           TEXT PRIMARY KEY,
			name         TEXT NOT NULL,
			total_jobs   INTEGER NOT NULL,
			pending_jobs INTEGER NOT NULL,
			failed_jobs  INTEGER NOT NULL DEFAULT 0,
			status       TEXT NOT NULL,
			catch_fired  INTEGER NOT NULL DEFAULT 0,
			then_job     TEXT,
			catch_job    TEXT,
			finally_job  TEXT,
			cancelled_at DATETIME,
			finished_at  DATETIME,
			created_at   DATETIME NOT NULL,
			updated_at   DATETIME NOT NULL
		)`
	}

	idx := `CREATE INDEX ` + batchesCreatedIndex + ` ON tjo_job_batches (created_at DESC)`
	return ensureSchema(ctx, b.db, b.dialect,
		schemaObject{name: "tjo_job_batches", ddl: table},
		mysqlTypes("tjo_job_batches", collation,
			mysqlColumn{name: "id", typ: mysqlKey}, mysqlColumn{name: "name", typ: mysqlKey},
			mysqlColumn{name: "then_job", typ: mysqlLong, null: true},
			mysqlColumn{name: "catch_job", typ: mysqlLong, null: true},
			mysqlColumn{name: "finally_job", typ: mysqlLong, null: true}),
		schemaObject{name: batchesCreatedIndex, indexOn: "tjo_job_batches", ddl: idx},
	)
}

// New starts building a named batch of jobs.
func (b *Batches) New(name string) *BatchBuilder {
	return &BatchBuilder{
		batches: b,
		name:    name,
	}
}

// BatchBuilder configures a batch of jobs and its callbacks before dispatch.
type BatchBuilder struct {
	batches    *Batches
	name       string
	jobs       []*Job
	thenFn     BatchCallback
	catchFn    BatchCatchCallback
	finallyFn  BatchCallback
	thenJob    *Job
	catchJob   *Job
	finallyJob *Job
}

// Add appends jobs to the batch.
func (bb *BatchBuilder) Add(jobs ...*Job) *BatchBuilder {
	bb.jobs = append(bb.jobs, jobs...)
	return bb
}

// Then registers an in-process callback invoked once when every job in the
// batch completes without error.
func (bb *BatchBuilder) Then(fn BatchCallback) *BatchBuilder {
	bb.thenFn = fn
	return bb
}

// Catch registers an in-process callback invoked once when the first job in
// the batch fails permanently.
func (bb *BatchBuilder) Catch(fn BatchCatchCallback) *BatchBuilder {
	bb.catchFn = fn
	return bb
}

// Finally registers an in-process callback invoked once when every job in the
// batch has finished, whether all succeeded or some failed.
func (bb *BatchBuilder) Finally(fn BatchCallback) *BatchBuilder {
	bb.finallyFn = fn
	return bb
}

// ThenJob registers a durable job enqueued once when every job in the batch
// completes without error. Survives restarts and multi-instance workers.
func (bb *BatchBuilder) ThenJob(job *Job) *BatchBuilder {
	bb.thenJob = job
	return bb
}

// CatchJob registers a durable job enqueued once when the first job in the
// batch fails permanently.
func (bb *BatchBuilder) CatchJob(job *Job) *BatchBuilder {
	bb.catchJob = job
	return bb
}

// FinallyJob registers a durable job enqueued once when every job in the batch
// has finished, regardless of failures.
func (bb *BatchBuilder) FinallyJob(job *Job) *BatchBuilder {
	bb.finallyJob = job
	return bb
}

// Dispatch creates the batch and enqueues all of its jobs atomically in one
// database transaction.
func (bb *BatchBuilder) Dispatch(ctx context.Context) (*Batch, error) {
	tx, err := bb.batches.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	batch, err := bb.dispatchTx(ctx, tx, true)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		bb.batches.deleteHooks(batch.ID)
		return nil, err
	}
	return batch, nil
}

// DispatchTx creates the batch and enqueues all of its jobs inside the caller's
// transaction tx. If tx rolls back, neither the batch nor any of its jobs exist.
//
// Only durable callbacks (ThenJob, CatchJob, FinallyJob) may be used with
// DispatchTx; attaching in-process Then, Catch or Finally closures returns
// ErrInProcessCallbacksWithTx so a rolled-back transaction cannot leak hooks.
func (bb *BatchBuilder) DispatchTx(ctx context.Context, tx *sql.Tx) (*Batch, error) {
	return bb.dispatchTx(ctx, tx, false)
}

func (bb *BatchBuilder) dispatchTx(ctx context.Context, tx *sql.Tx, allowInProcess bool) (*Batch, error) {
	if bb.batches == nil || bb.batches.queue == nil {
		return nil, errors.New("jobs: Batches requires an SQLQueue")
	}
	if tx == nil {
		return nil, errors.New("jobs: DispatchTx requires a non-nil transaction")
	}
	if len(bb.jobs) == 0 {
		return nil, errors.New("jobs: batch must contain at least one job")
	}
	hasInProcess := bb.thenFn != nil || bb.catchFn != nil || bb.finallyFn != nil
	if hasInProcess && !allowInProcess {
		return nil, ErrInProcessCallbacksWithTx
	}

	// The callback jobs run for the dispatch's tenant, as its jobs do; their
	// PushTx at settlement has no request context to take it from (#171).
	for _, j := range []*Job{bb.thenJob, bb.catchJob, bb.finallyJob} {
		if j != nil {
			if err := stampTenant(ctx, j); err != nil {
				return nil, err
			}
		}
	}

	thenRaw, err := encodeCallbackJob(bb.thenJob)
	if err != nil {
		return nil, fmt.Errorf("jobs: encode then job: %w", err)
	}
	catchRaw, err := encodeCallbackJob(bb.catchJob)
	if err != nil {
		return nil, fmt.Errorf("jobs: encode catch job: %w", err)
	}
	finallyRaw, err := encodeCallbackJob(bb.finallyJob)
	if err != nil {
		return nil, fmt.Errorf("jobs: encode finally job: %w", err)
	}

	batchID := generateJobID()
	now := bb.batches.clock()

	inserted := 0
	for _, j := range bb.jobs {
		if j == nil {
			continue
		}
		j.BatchID = batchID
		if err := bb.batches.queueFor(j.Queue).PushTx(ctx, tx, j); err != nil {
			return nil, err
		}
		if !j.Deduplicated {
			inserted++
		}
	}
	if inserted == 0 {
		return nil, errors.New("jobs: every job in the batch was deduplicated; nothing to dispatch")
	}

	name := bb.name
	if name == "" {
		name = "batch-" + batchID[:8]
	}

	if _, err := tx.ExecContext(ctx, bb.batches.rebind(
		`INSERT INTO tjo_job_batches
		 (id, name, total_jobs, pending_jobs, failed_jobs, status, catch_fired,
		  then_job, catch_job, finally_job, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 0, ?, 0, ?, ?, ?, ?, ?)`),
		batchID, name, inserted, inserted, string(BatchStatusRunning),
		thenRaw, catchRaw, finallyRaw, now, now); err != nil {
		return nil, err
	}

	if hasInProcess {
		bb.batches.hooksMu.Lock()
		dispatchTenant, _ := tenant.From(ctx)
		bb.batches.hooks[batchID] = &batchHooks{
			tenant:    dispatchTenant,
			thenFn:    bb.thenFn,
			catchFn:   bb.catchFn,
			finallyFn: bb.finallyFn,
		}
		bb.batches.hooksMu.Unlock()
	}

	return &Batch{
		ID:          batchID,
		Name:        name,
		TotalJobs:   inserted,
		PendingJobs: inserted,
		Status:      BatchStatusRunning,
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

func (b *Batches) deleteHooks(id string) {
	b.hooksMu.Lock()
	delete(b.hooks, id)
	b.hooksMu.Unlock()
}

func (b *Batches) getHooks(id string) *batchHooks {
	b.hooksMu.RLock()
	h := b.hooks[id]
	b.hooksMu.RUnlock()
	return h
}

// Find returns the current state of one batch, or ErrBatchNotFound.
func (b *Batches) Find(ctx context.Context, id string) (*Batch, error) {
	row := b.db.QueryRowContext(ctx, b.rebind(
		`SELECT id, name, total_jobs, pending_jobs, failed_jobs, status,
		        cancelled_at, finished_at, created_at, updated_at
		 FROM tjo_job_batches WHERE id = ?`), id)
	batch, err := scanBatch(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBatchNotFound
	}
	if err != nil {
		return nil, err
	}
	return &batch, nil
}

// Recent returns the most recently created batches, newest first.
func (b *Batches) Recent(ctx context.Context, limit int) ([]Batch, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	rows, err := b.db.QueryContext(ctx, b.rebind(
		`SELECT id, name, total_jobs, pending_jobs, failed_jobs, status,
		        cancelled_at, finished_at, created_at, updated_at
		 FROM tjo_job_batches ORDER BY created_at DESC LIMIT ?`), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Batch
	for rows.Next() {
		batch, err := scanBatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, batch)
	}
	return out, rows.Err()
}

// Cancel marks a batch as cancelled so Then callbacks do not fire when
// remaining jobs settle.
func (b *Batches) Cancel(ctx context.Context, id string) error {
	now := b.clock()
	res, err := b.db.ExecContext(ctx, b.rebind(
		`UPDATE tjo_job_batches
		 SET status = ?, cancelled_at = ?, updated_at = ?
		 WHERE id = ? AND finished_at IS NULL`),
		string(BatchStatusCancelled), now, now, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrBatchNotFound
	}
	return nil
}

type batchScanner interface {
	Scan(dest ...any) error
}

func scanBatch(s batchScanner) (Batch, error) {
	var (
		batch     Batch
		statusStr string
		cancelled sql.NullTime
		finished  sql.NullTime
	)
	if err := s.Scan(
		&batch.ID, &batch.Name, &batch.TotalJobs, &batch.PendingJobs, &batch.FailedJobs,
		&statusStr, &cancelled, &finished, &batch.CreatedAt, &batch.UpdatedAt,
	); err != nil {
		return Batch{}, err
	}
	batch.Status = BatchStatus(statusStr)
	if cancelled.Valid {
		t := cancelled.Time
		batch.CancelledAt = &t
	}
	if finished.Valid {
		t := finished.Time
		batch.FinishedAt = &t
	}
	return batch, nil
}

// batchSettlePlan captures in-process hooks to execute AFTER the settlement
// database transaction commits. Durable callback jobs (ThenJob, CatchJob,
// FinallyJob) are already pushed inside the same transaction by settleInTx.
type batchSettlePlan struct {
	batchID       string
	batch         *Batch
	cause         error
	catchClaimed  bool
	finishClaimed bool
	hooks         *batchHooks
	catchCh       chan struct{}
	catchEndOnce  *sync.Once
}

func (p *batchSettlePlan) finishLocalCatch() {
	if p.catchEndOnce == nil {
		return
	}
	p.catchEndOnce.Do(func() {
		close(p.catchCh)
	})
}

func (p *batchSettlePlan) cancelLocalCatch() {
	if p.hooks != nil && p.catchCh != nil {
		p.hooks.mu.Lock()
		if p.hooks.catchDone == p.catchCh {
			p.hooks.catchDone = nil
		}
		p.hooks.mu.Unlock()
	}
	p.finishLocalCatch()
}

// settleInTx updates batch counters, claims Catch and Finish transitions, and
// inserts durable CatchJob, ThenJob and FinallyJob rows inside tx (the same
// transaction that runs the fenced terminal tjo_jobs UPDATE).
func (b *Batches) settleInTx(ctx context.Context, tx *sql.Tx, batchID string, failed bool, cause error, now time.Time) (batchSettlePlan, error) {
	var (
		catchClaimed  bool
		finishClaimed bool
	)

	if failed {
		if _, err := tx.ExecContext(ctx, b.rebind(
			`UPDATE tjo_job_batches
			 SET failed_jobs = failed_jobs + 1,
			     pending_jobs = CASE WHEN pending_jobs > 0 THEN pending_jobs - 1 ELSE 0 END,
			     updated_at = ?
			 WHERE id = ?`),
			now, batchID); err != nil {
			return batchSettlePlan{}, err
		}

		res, err := tx.ExecContext(ctx, b.rebind(
			`UPDATE tjo_job_batches SET catch_fired = 1, updated_at = ?
			 WHERE id = ? AND failed_jobs > 0 AND catch_fired = 0`),
			now, batchID)
		if err != nil {
			return batchSettlePlan{}, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return batchSettlePlan{}, err
		} else if n == 1 {
			catchClaimed = true
		}
	} else {
		if _, err := tx.ExecContext(ctx, b.rebind(
			`UPDATE tjo_job_batches
			 SET pending_jobs = CASE WHEN pending_jobs > 0 THEN pending_jobs - 1 ELSE 0 END,
			     updated_at = ?
			 WHERE id = ?`),
			now, batchID); err != nil {
			return batchSettlePlan{}, err
		}
	}

	res, err := tx.ExecContext(ctx, b.rebind(
		`UPDATE tjo_job_batches
		 SET status = CASE
		       WHEN failed_jobs > 0 THEN 'failed'
		       WHEN cancelled_at IS NOT NULL THEN 'cancelled'
		       ELSE 'completed'
		     END,
		     finished_at = ?,
		     updated_at = ?
		 WHERE id = ? AND pending_jobs = 0 AND finished_at IS NULL`),
		now, now, batchID)
	if err != nil {
		return batchSettlePlan{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return batchSettlePlan{}, err
	} else if n == 1 {
		finishClaimed = true
	}

	if !catchClaimed && !finishClaimed {
		return batchSettlePlan{}, nil
	}

	batch, thenRaw, catchRaw, finallyRaw, err := b.loadWithCallbackJobsTx(ctx, tx, batchID)
	if err != nil {
		return batchSettlePlan{}, err
	}

	if catchClaimed {
		if err := b.pushCallbackJobTx(ctx, tx, "catch", catchRaw); err != nil {
			return batchSettlePlan{}, err
		}
	}
	if finishClaimed {
		if batch.FailedJobs == 0 && batch.CancelledAt == nil {
			if err := b.pushCallbackJobTx(ctx, tx, "then", thenRaw); err != nil {
				return batchSettlePlan{}, err
			}
		}
		if err := b.pushCallbackJobTx(ctx, tx, "finally", finallyRaw); err != nil {
			return batchSettlePlan{}, err
		}
	}

	plan := batchSettlePlan{
		batchID:       batchID,
		batch:         batch,
		cause:         cause,
		catchClaimed:  catchClaimed,
		finishClaimed: finishClaimed,
		hooks:         b.getHooks(batchID),
	}

	// Register in-flight local Catch BEFORE tx.Commit releases the row lock on
	// tjo_job_batches, so a concurrent worker on this instance finishing the
	// last job immediately after commit waits for Catch to finish before
	// invoking Finally and clearing hooks.
	if catchClaimed && plan.hooks != nil && plan.hooks.catchFn != nil {
		ch := make(chan struct{})
		plan.hooks.mu.Lock()
		plan.hooks.catchDone = ch
		plan.hooks.mu.Unlock()
		plan.catchCh = ch
		plan.catchEndOnce = &sync.Once{}
	}

	return plan, nil
}

// runInProcessHooks invokes in-process Catch, Then and Finally callbacks after
// the settlement transaction has committed, using an independent context so
// settleTimeout never cancels a slow callback.
func (b *Batches) runInProcessHooks(plan batchSettlePlan) {
	if !plan.catchClaimed && !plan.finishClaimed {
		return
	}
	hooks := plan.hooks
	if hooks == nil {
		return
	}
	// The dispatch's tenant, as the batch's jobs have it (#171).
	cbCtx := tenant.With(context.Background(), hooks.tenant)

	if plan.catchClaimed {
		if hooks.catchFn != nil {
			func() {
				defer plan.finishLocalCatch()
				b.invokeCallback("catch", plan.batch, func() error {
					return hooks.catchFn(cbCtx, plan.batch, plan.cause)
				})
			}()
		} else {
			plan.finishLocalCatch()
		}
	}

	if plan.finishClaimed {
		// If another goroutine on this instance claimed Catch, wait for it to
		// complete before running Finally so Catch always precedes Finally.
		if !plan.catchClaimed {
			hooks.mu.Lock()
			waitCh := hooks.catchDone
			hooks.mu.Unlock()
			if waitCh != nil {
				<-waitCh
			}
		}

		b.deleteHooks(plan.batchID)

		if plan.batch.FailedJobs == 0 && plan.batch.CancelledAt == nil && hooks.thenFn != nil {
			b.invokeCallback("then", plan.batch, func() error {
				return hooks.thenFn(cbCtx, plan.batch)
			})
		}
		if hooks.finallyFn != nil {
			b.invokeCallback("finally", plan.batch, func() error {
				return hooks.finallyFn(cbCtx, plan.batch)
			})
		}
	}
}

func (b *Batches) loadWithCallbackJobsTx(ctx context.Context, tx *sql.Tx, batchID string) (*Batch, sql.NullString, sql.NullString, sql.NullString, error) {
	var (
		batch      Batch
		statusStr  string
		cancelled  sql.NullTime
		finished   sql.NullTime
		thenRaw    sql.NullString
		catchRaw   sql.NullString
		finallyRaw sql.NullString
	)
	err := tx.QueryRowContext(ctx, b.rebind(
		`SELECT id, name, total_jobs, pending_jobs, failed_jobs, status,
		        cancelled_at, finished_at, created_at, updated_at,
		        then_job, catch_job, finally_job
		 FROM tjo_job_batches WHERE id = ?`), batchID).Scan(
		&batch.ID, &batch.Name, &batch.TotalJobs, &batch.PendingJobs, &batch.FailedJobs,
		&statusStr, &cancelled, &finished, &batch.CreatedAt, &batch.UpdatedAt,
		&thenRaw, &catchRaw, &finallyRaw,
	)
	if err != nil {
		return nil, sql.NullString{}, sql.NullString{}, sql.NullString{}, err
	}
	batch.Status = BatchStatus(statusStr)
	if cancelled.Valid {
		t := cancelled.Time
		batch.CancelledAt = &t
	}
	if finished.Valid {
		t := finished.Time
		batch.FinishedAt = &t
	}
	return &batch, thenRaw, catchRaw, finallyRaw, nil
}

func (b *Batches) invokeCallback(kind string, batch *Batch, fn func() error) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("jobs: batch callback panicked", "callback", kind, "batch", batch.ID, "panic", rec)
		}
	}()
	if err := fn(); err != nil {
		slog.Error("jobs: batch callback failed", "callback", kind, "batch", batch.ID, "error", err)
	}
}

func (b *Batches) pushCallbackJobTx(ctx context.Context, tx *sql.Tx, kind string, raw sql.NullString) error {
	if !raw.Valid || raw.String == "" || b.queue == nil {
		return nil
	}
	job, err := decodeCallbackJob(raw, b.queue.Name())
	if err != nil {
		return fmt.Errorf("jobs: decode %s callback job: %w", kind, err)
	}
	if job == nil {
		return nil
	}
	if b.beforeCallbackPushTx != nil {
		if err := b.beforeCallbackPushTx(kind, job); err != nil {
			return err
		}
	}
	return b.queueFor(job.Queue).PushTx(ctx, tx, job)
}
