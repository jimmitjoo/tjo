package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
)

// ErrNoJob is returned by TryPop when the queue is empty.
var ErrNoJob = errors.New("jobs: no job available")

// Dialect selects the locking strategy and placeholder style.
type Dialect int

const (
	// DialectPostgres uses $1 placeholders and SELECT ... FOR UPDATE SKIP LOCKED.
	DialectPostgres Dialect = iota
	// DialectMySQL uses ? placeholders and SELECT ... FOR UPDATE SKIP LOCKED
	// (MySQL 8.0+ / MariaDB 10.6+).
	DialectMySQL
	// DialectSQLite uses ? placeholders and claim-by-update under the write
	// lock, because SQLite has no SKIP LOCKED.
	DialectSQLite
)

// TxEnqueuer is a Queue that can enqueue inside a caller's transaction.
//
// This is the entire reason SQLQueue exists. An Enqueue that opens its own
// connection cannot participate in the transaction that motivated the job, so
// the classic failure is available by construction: write the user, enqueue the
// welcome email, roll the transaction back, and the email still sends. Putting
// the insert in the same transaction as the data makes that impossible rather
// than unlikely.
type TxEnqueuer interface {
	Queue
	PushTx(ctx context.Context, tx *sql.Tx, job *Job) error
}

// SQLQueue stores jobs in the application's own database.
//
// The argument is not throughput. It is that a small team stops operating a
// second service for something the database it already runs can do, and that
// transactional enqueue removes a bug class rather than making it rarer.
type SQLQueue struct {
	db      *sql.DB
	name    string
	dialect Dialect

	// LockTimeout is how long a claim lasts without being extended, after
	// which another worker may take the job. It bounds recovery after a worker
	// dies mid-job. It does not bound the job: Worker extends the claim every
	// third of this while the handler runs, so a handler may run for longer
	// than LockTimeout and still be the only one running.
	//
	// What it cannot do is stop a handler that has lost its claim, because the
	// database was unreachable for most of a LockTimeout or the process was
	// frozen for all of it. The handler's context is cancelled and nothing it
	// writes to the queue afterwards is applied, but whatever it did elsewhere
	// before it noticed is done. Jobs must therefore be idempotent, which is
	// true of any at-least-once queue and is worth saying out loud.
	//
	// Claims are timed by the clock of the instance that writes them, so the
	// instances sharing a queue need clocks that agree to well within this.
	LockTimeout time.Duration

	// now replaces the clock in tests, which is the only way to walk a
	// timeline of claims, crashes and restarts without sleeping through it.
	now func() time.Time

	// beforeFold runs in Migrate right after ensureSchema and before folding
	// legacy waiting statuses, so tests can cancel ctx as a slow index build
	// would.
	beforeFold func()

	// swept is when this process last returned expired claims to the queue.
	// It starts at zero and lives in memory only, so the first claim a
	// process makes sweeps, however recently some other process, or this one
	// before a restart, did.
	sweepMu sync.Mutex
	swept   time.Time

	// batches tracks batch progress when jobs with BatchID complete or fail.
	batches *Batches

	// afterBatchCommit is a test hook invoked right after a batch settlement
	// transaction commits, allowing tests to simulate a lost commit ack.
	afterBatchCommit func(batchID string) error
}

// NewSQLQueue returns a queue backed by db. Call Migrate once before use.
func NewSQLQueue(db *sql.DB, name string, dialect Dialect) *SQLQueue {
	return &SQLQueue{db: db, name: name, dialect: dialect, LockTimeout: 5 * time.Minute}
}

// SetBatches attaches a batch tracker so Complete, Fail and abandoned-job
// sweeps update tjo_job_batches and fire batch callbacks automatically.
func (q *SQLQueue) SetBatches(b *Batches) {
	q.batches = b
}

func (q *SQLQueue) Name() string { return q.name }

// clock is the time every statement is stamped with and compared against.
// SetClock replaces time.Now for claims, delays and leases, as the
// application's Clock does. Call it before the queue is used.
func (q *SQLQueue) SetClock(now func() time.Time) { q.now = now }

func (q *SQLQueue) clock() time.Time {
	if q.now != nil {
		return q.now().UTC()
	}
	return time.Now().UTC()
}

// rebind rewrites a query written with ? into the dialect's placeholders.
func (q *SQLQueue) rebind(query string) string { return rebind(q.dialect, query) }

// rebind rewrites a query written with ? into dialect's placeholders.
func rebind(dialect Dialect, query string) string {
	if dialect != DialectPostgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Migrate creates the jobs table and its index, whichever of them is missing.
// See ensureSchema for what it does not do when they are there.
func (q *SQLQueue) Migrate(ctx context.Context) error {
	key, collation, err := keyType(ctx, q.db, q.dialect)
	if err != nil {
		return err
	}
	var table string

	switch q.dialect {
	case DialectPostgres:
		table = `CREATE TABLE IF NOT EXISTS tjo_jobs (
			id           TEXT PRIMARY KEY,
			queue        TEXT NOT NULL,
			type         TEXT NOT NULL,
			priority     INTEGER NOT NULL DEFAULT 0,
			payload      TEXT NOT NULL,
			status       TEXT NOT NULL,
			attempts     INTEGER NOT NULL DEFAULT 0,
			max_attempts INTEGER NOT NULL DEFAULT 3,
			scheduled_at TIMESTAMPTZ,
			locked_at    TIMESTAMPTZ,
			locked_by    TEXT,
			last_error   TEXT,
			unique_key      TEXT,
			unique_key_orig TEXT,
			batch_id        TEXT,
			wake_requested  BOOLEAN NOT NULL DEFAULT FALSE,
			tenant          TEXT,
			created_at   TIMESTAMPTZ NOT NULL,
			updated_at   TIMESTAMPTZ NOT NULL
		)`
	case DialectMySQL:
		// DATETIME(6), not DATETIME. Without a precision MySQL rounds to the
		// whole second, so every job enqueued in the same second had the same
		// created_at and came out in no particular order, and a delay or a
		// backoff could fire up to half a second early.
		table = `CREATE TABLE IF NOT EXISTS tjo_jobs (
			id           ` + key + ` PRIMARY KEY,
			queue        ` + key + ` NOT NULL,
			type         ` + key + ` NOT NULL,
			priority     INT NOT NULL DEFAULT 0,
			payload      ` + mysqlLong + ` NOT NULL,
			status       VARCHAR(32) NOT NULL,
			attempts     INT NOT NULL DEFAULT 0,
			max_attempts INT NOT NULL DEFAULT 3,
			scheduled_at DATETIME(6) NULL,
			locked_at    DATETIME(6) NULL,
			locked_by    ` + key + ` NULL,
			last_error   TEXT NULL,
			unique_key      ` + key + ` NULL,
			unique_key_orig ` + key + ` NULL,
			batch_id        ` + key + ` NULL,
			wake_requested  BOOLEAN NOT NULL DEFAULT FALSE,
			tenant          ` + key + ` NULL,
			created_at   DATETIME(6) NOT NULL,
			updated_at   DATETIME(6) NOT NULL
		)`
	default:
		table = `CREATE TABLE IF NOT EXISTS tjo_jobs (
			id           TEXT PRIMARY KEY,
			queue        TEXT NOT NULL,
			type         TEXT NOT NULL,
			priority     INTEGER NOT NULL DEFAULT 0,
			payload      TEXT NOT NULL,
			status       TEXT NOT NULL,
			attempts     INTEGER NOT NULL DEFAULT 0,
			max_attempts INTEGER NOT NULL DEFAULT 3,
			scheduled_at DATETIME,
			locked_at    DATETIME,
			locked_by    TEXT,
			last_error   TEXT,
			unique_key      TEXT,
			unique_key_orig TEXT,
			batch_id        TEXT,
			wake_requested  INTEGER NOT NULL DEFAULT 0,
			tenant          TEXT,
			created_at   DATETIME NOT NULL,
			updated_at   DATETIME NOT NULL
		)`
	}

	var addUniqueCol, addUniqueOrigCol, addBatchCol, addWakeCol, addTenantCol, uniqueIdx, batchIdx string
	switch q.dialect {
	case DialectMySQL:
		addUniqueCol = `ALTER TABLE tjo_jobs ADD COLUMN unique_key ` + key + ` NULL`
		addUniqueOrigCol = `ALTER TABLE tjo_jobs ADD COLUMN unique_key_orig ` + key + ` NULL`
		addBatchCol = `ALTER TABLE tjo_jobs ADD COLUMN batch_id ` + key + ` NULL`
		addWakeCol = `ALTER TABLE tjo_jobs ADD COLUMN wake_requested BOOLEAN NOT NULL DEFAULT FALSE`
		addTenantCol = `ALTER TABLE tjo_jobs ADD COLUMN tenant ` + key + ` NULL`
		// MySQL and MariaDB have no partial unique indexes; NULLs are distinct,
		// so clearing unique_key on terminal status (and in sweep for rows left
		// by older binaries during a rolling deploy) keeps uniqueness active
		// only while pending or running.
		uniqueIdx = `CREATE UNIQUE INDEX ` + uniqueIndex + ` ON tjo_jobs (queue, unique_key)`
		batchIdx = `CREATE INDEX ` + batchIndex + ` ON tjo_jobs (batch_id)`
	default:
		addUniqueCol = `ALTER TABLE tjo_jobs ADD COLUMN unique_key TEXT`
		addUniqueOrigCol = `ALTER TABLE tjo_jobs ADD COLUMN unique_key_orig TEXT`
		addBatchCol = `ALTER TABLE tjo_jobs ADD COLUMN batch_id TEXT`
		addTenantCol = `ALTER TABLE tjo_jobs ADD COLUMN tenant TEXT`
		addWakeCol = `ALTER TABLE tjo_jobs ADD COLUMN wake_requested BOOLEAN NOT NULL DEFAULT FALSE`
		if q.dialect != DialectPostgres {
			addWakeCol = `ALTER TABLE tjo_jobs ADD COLUMN wake_requested INTEGER NOT NULL DEFAULT 0`
		}
		// Partial unique index on active statuses: even if an older binary during
		// a rolling deploy marks a job completed or failed without clearing
		// unique_key, the row drops out of the index immediately.
		uniqueIdx = `CREATE UNIQUE INDEX ` + uniqueIndex + ` ON tjo_jobs (queue, unique_key) ` + activeUniquePredicate
		batchIdx = `CREATE INDEX ` + batchIndex + ` ON tjo_jobs (batch_id) WHERE batch_id IS NOT NULL`
	}

	// The claim reads the waiting rows of one queue in priority and creation
	// order, and the sweep its running ones, so the index leads with queue and
	// status followed by priority DESC, created_at ASC. Without the matching
	// sort order every claim sorts the entire waiting backlog, and on MySQL
	// FOR UPDATE SKIP LOCKED holds every row it sorted before LIMIT 1.
	//
	// A statement of its own on every database, MySQL included. MySQL has no
	// CREATE INDEX IF NOT EXISTS, so for a while its index was part of CREATE
	// TABLE instead, and a table that already existed never got one: before
	// that, Migrate on MySQL created the table and then failed on the index,
	// every time, so every MySQL table made by it is such a table.
	index := `CREATE INDEX ` + claimIndex + ` ON tjo_jobs (queue, status, priority DESC, created_at ASC)`

	if err := ensureSchema(ctx, q.db, q.dialect,
		schemaObject{name: "tjo_jobs", ddl: table},
		schemaObject{name: "unique_key", columnOn: "tjo_jobs", ddl: addUniqueCol},
		schemaObject{name: "unique_key_orig", columnOn: "tjo_jobs", ddl: addUniqueOrigCol},
		schemaObject{name: "batch_id", columnOn: "tjo_jobs", ddl: addBatchCol},
		// Set by Notify on a running workflow, read by Park (#349).
		schemaObject{name: "wake_requested", columnOn: "tjo_jobs", ddl: addWakeCol},
		// The tenant a job runs for (#171).
		schemaObject{name: "tenant", columnOn: "tjo_jobs", ddl: addTenantCol},
		mysqlTypes("tjo_jobs", collation,
			mysqlColumn{name: "id", typ: mysqlKey}, mysqlColumn{name: "queue", typ: mysqlKey},
			mysqlColumn{name: "type", typ: mysqlKey}, mysqlColumn{name: "locked_by", typ: mysqlKey, null: true},
			mysqlColumn{name: "unique_key", typ: mysqlKey, null: true},
			mysqlColumn{name: "unique_key_orig", typ: mysqlKey, null: true},
			mysqlColumn{name: "batch_id", typ: mysqlKey, null: true},
			mysqlColumn{name: "tenant", typ: mysqlKey, null: true},
			mysqlColumn{name: "payload", typ: mysqlLong}),
		schemaObject{name: claimIndex, indexOn: "tjo_jobs", ddl: index},
		schemaObject{name: uniqueIndex, indexOn: "tjo_jobs", required: true, ddl: uniqueIdx},
		schemaObject{name: batchIndex, indexOn: "tjo_jobs", ddl: batchIdx},
	); err != nil {
		return err
	}

	// Legacy tjo_jobs_claim is intentionally kept during this release: dropping
	// it during a rolling deploy causes older instances starting up afterwards
	// to rebuild it (blocking inserts on Postgres). Operators can drop it once
	// every instance runs v0.17.0.

	if q.beforeFold != nil {
		q.beforeFold()
	}

	// Fold rows left at legacy waiting statuses ('retrying', 'scheduled') into
	// 'pending' so the single-status claim sees them immediately. Best effort:
	// on a large table a slow index build can exhaust setupSQLQueue's startup
	// context before this runs, and sweep plus the empty-claim fallback fold
	// those rows anyway. Scoped to this queue so it uses the (queue, status)
	// index prefix and never scans settled rows.
	if _, err := q.normalizeLegacyStatuses(ctx); err != nil {
		slog.Warn("jobs: could not normalize legacy waiting statuses during migrate; sweep will fold them",
			"queue", q.name, "error", err)
	}
	return nil
}

const (
	// claimIndex serves the claim query in priority and creation order without
	// sorting the waiting rows.
	claimIndex = "tjo_jobs_claim_order"

	// legacyClaimIndex is the earlier ascending index replaced by claimIndex.
	legacyClaimIndex = "tjo_jobs_claim"

	// uniqueIndex enforces at most one active job per (queue, unique_key).
	uniqueIndex = "tjo_jobs_unique_active"

	// batchIndex accelerates batch-scoped job lookups.
	batchIndex = "tjo_jobs_batch_id"
)

// schemaObject is a table, column or index the queue needs, and how to make it.
type schemaObject struct {
	name     string
	indexOn  string        // the table, when this is an index
	columnOn string        // the table, when this is a column added via ALTER TABLE
	typesOn  string        // the table, when this is the MySQL types of its columns
	types    []mysqlColumn // those columns
	required bool          // fail migration instead of warning if an index cannot be created
	ddl      string
}

// mysqlKey marks a mysqlColumn rows are looked up by. Its type is
// sqlkeys.Type(collation, maxUniqueKeyLen): exact, so a key is the bytes it
// was given, as on Postgres and SQLite. The server's default collation
// ignores case and accents (#351), and utf8mb4_bin, which came next, trailing
// spaces (#444).
const mysqlKey = "key"

// keyType is the MySQL type of a key column on the server db reaches, and
// its collation. On other dialects both are "", and nothing uses them.
func keyType(ctx context.Context, db *sql.DB, dialect Dialect) (typ, collation string, err error) {
	if dialect != DialectMySQL {
		return "", "", nil
	}
	if collation, err = sqlkeys.Collation(ctx, db); err != nil {
		return "", "", fmt.Errorf("jobs: migrate: %w", err)
	}
	return sqlkeys.Type(collation, maxUniqueKeyLen), collation, nil
}

// mysqlLong is the MySQL type of a column that holds a value: a payload, a
// step result, a serialized job. TEXT holds 65,535 bytes, and a longer value
// was refused, or cut off where sql_mode is not strict (#352).
const mysqlLong = "LONGTEXT"

// mysqlColumn is a column and the MySQL type this version declares it with.
type mysqlColumn struct {
	name string
	typ  string // mysqlKey or mysqlLong
	null bool
}

// has is the condition on information_schema.columns for c having its type:
// for a key, a VARCHAR, not a TEXT from before #351, in an exact collation.
func (c mysqlColumn) has() string {
	if c.typ == mysqlKey {
		return `(column_name = ? AND data_type = 'varchar' AND LOWER(collation_name) IN ('` +
			strings.Join(sqlkeys.Exacts(), "', '") + `'))`
	}
	return `(column_name = ? AND data_type = 'longtext')`
}

// mysqlTypes is a table's columns having the types this version declares,
// which MySQL tables made before #351 and #352 do not: keys that ignore case
// and accents, and values cut off at 64 KB. Nor do tables made before #444:
// keys in utf8mb4_bin, which ignores trailing spaces. Other dialects have
// none of these.
//
// ensureSchema says the ALTER TABLE that converts them and never runs it.
// Changing a column's collation rebuilds the table with ALGORITHM=COPY, which
// blocks every write to it until the copy is done; tjo_jobs keeps settled
// jobs and tjo_workflow_steps every checkpoint, and Migrate runs at start,
// with 30 seconds. Run at start, a large table would stop the queue for the
// whole copy, or the copy would be cancelled and rolled back on every start.
//
// The ALTER cannot collide: rows equal byte for byte were equal under the
// older collation too, so its keys already kept them apart.
func mysqlTypes(table, collation string, columns ...mysqlColumn) schemaObject {
	o := schemaObject{name: table + " column types", typesOn: table, types: columns}
	modify := make([]string, len(columns))
	for i, c := range columns {
		null := " NOT NULL"
		if c.null {
			null = " NULL"
		}
		typ := c.typ
		if typ == mysqlKey {
			typ = sqlkeys.Type(collation, maxUniqueKeyLen)
		}
		modify[i] = "MODIFY " + c.name + " " + typ + null
	}
	o.ddl = "ALTER TABLE " + table + " " + strings.Join(modify, ", ")
	return o
}

// ensureSchema creates the objects that do not exist, and runs no DDL at all
// for those that do.
//
// It looks first. Migrate used to send CREATE TABLE IF NOT EXISTS on every
// start and let the database decide, which has three ways of failing an
// application that has done nothing wrong:
//
//   - A role with rights to the rows and none to the schema, which is how a
//     production database should be set up, is refused the statement before
//     the database gets as far as noticing the table is there. Postgres:
//     "permission denied for schema public", on every boot.
//   - IF NOT EXISTS is not atomic on Postgres. Several instances starting
//     together on a new database all find no table and all create it, and all
//     but one fail ("relation already exists", or a duplicate key in pg_type).
//     Four instances, thirty tries, thirty failures.
//   - It says nothing about what is in a table that does exist, such as
//     whether it has the index.
//
// So: look, create only what is missing, and when creating fails look again,
// because the usual reason is that another instance has just done it.
//
// On Postgres looking again is not enough: the loser of a CREATE TABLE IF NOT
// EXISTS race failed with 42710 and still did not find the winner's table
// (#486). So there, what is missing is created under pglock, one instance at a
// time, each finding what the one before it made. A start on a complete
// schema finds nothing missing and takes no lock.
func ensureSchema(ctx context.Context, db *sql.DB, dialect Dialect, objects ...schemaObject) error {
	if dialect != DialectPostgres {
		return ensureObjects(ctx, db, dialect, objects)
	}
	return pglock.Ensure(ctx, db, pglock.JobsSchema,
		func(q pglock.Querier) bool { return anyMissing(ctx, q, dialect, objects) },
		func(q pglock.Querier) error { return ensureObjects(ctx, q, dialect, objects) })
}

// anyMissing reports whether an object is missing, or could not be looked
// for: either way ensureObjects has work to do.
func anyMissing(ctx context.Context, db pglock.Querier, dialect Dialect, objects []schemaObject) bool {
	for _, o := range objects {
		if exists, err := schemaHas(ctx, db, dialect, o); err != nil || !exists {
			return true
		}
	}
	return false
}

func ensureObjects(ctx context.Context, db pglock.Querier, dialect Dialect, objects []schemaObject) error {
	for _, o := range objects {
		if o.typesOn != "" {
			// Said, never run: see mysqlTypes.
			exists, err := schemaHas(ctx, db, dialect, o)
			if err != nil {
				return fmt.Errorf("jobs: migrate: looking for %s: %w", o.name, err)
			}
			if !exists {
				slog.Warn("jobs: this table has column types from an older version, with keys that ignore case and accents or trailing spaces, or values cut off at 64 KB; run the ddl once, at a quiet moment",
					"table", o.typesOn, "ddl", o.ddl)
			}
			continue
		}

		// Looking and creating are tried again when they lose to another
		// instance's DDL: MySQL's 1213 (#508).
		failed := sqlerr.Ensure(ctx, db, o.name, o.ddl, func() (bool, error) { return schemaHas(ctx, db, dialect, o) })
		if failed == nil {
			continue
		}
		var look *sqlerr.LookError
		if errors.As(failed, &look) {
			return fmt.Errorf("jobs: migrate: looking for %s: %w", o.name, look.Err)
		}

		if o.indexOn != "" && !o.required {
			// The queue is correct without its index and slow without it, and
			// an application that cannot start is worse than a slow one. So
			// this is said loudly, on every start, and is not an error.
			slog.Warn("jobs: could not create index, so every poll reads the whole table; run the ddl as a role that may",
				"index", o.name, "table", o.indexOn, "error", failed, "ddl", o.ddl)
			continue
		}
		return fmt.Errorf("jobs: migrate: %w\nIf this role may not alter the schema, run this once as one that may:\n%s", failed, o.ddl)
	}
	return nil
}

// schemaHas reports whether a table, column or index exists, by reading the
// catalogue, which any role that can use the table may do.
func schemaHas(ctx context.Context, db pglock.Querier, dialect Dialect, o schemaObject) (bool, error) {
	var (
		query string
		args  []any
		want  = 1
	)
	switch {
	case o.typesOn != "" && dialect != DialectMySQL:
		return true, nil
	case o.typesOn != "":
		has := make([]string, len(o.types))
		args = []any{o.typesOn}
		for i, c := range o.types {
			has[i] = c.has()
			args = append(args, c.name)
		}
		query = `SELECT COUNT(*) FROM information_schema.columns
		         WHERE table_schema = DATABASE() AND table_name = ? AND (` + strings.Join(has, " OR ") + `)`
		want = len(o.types)
	case o.columnOn != "" && dialect == DialectPostgres:
		query = `SELECT COUNT(*) FROM pg_attribute WHERE attrelid = to_regclass($1) AND attname = $2 AND NOT attisdropped`
		args = []any{o.columnOn, o.name}
	case o.columnOn != "" && dialect == DialectMySQL:
		query = `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`
		args = []any{o.columnOn, o.name}
	case o.columnOn != "":
		query = `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`
		args = []any{o.columnOn, o.name}
	case dialect == DialectPostgres:
		// Resolved along the search path, as the unqualified name in the DDL
		// and in every query is.
		query, args = `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`, []any{o.name}
	case dialect == DialectMySQL && o.indexOn != "":
		query = `SELECT COUNT(*) FROM information_schema.statistics
		         WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`
		args = []any{o.indexOn, o.name}
	case dialect == DialectMySQL:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`
		args = []any{o.name}
	case o.indexOn != "":
		query, args = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, []any{o.name}
	default:
		query, args = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, []any{o.name}
	}

	var n int
	if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	return n >= want, nil
}

// activeUniquePredicate is the partial unique index filter on PostgreSQL and
// SQLite. Matching the exact same predicate in ON CONFLICT lets duplicates
// resolve cleanly without aborting the caller's transaction while terminal rows
// drop out of the index even when settled by an older binary.
const activeUniquePredicate = `WHERE unique_key IS NOT NULL AND status IN ('pending', 'running', 'retrying', 'scheduled')`

const (
	insertPlainJobCols = `(id, queue, type, priority, payload, status, attempts, max_attempts, scheduled_at, created_at, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	insertFullJobCols = `(id, queue, type, priority, payload, status, attempts, max_attempts, scheduled_at, unique_key, unique_key_orig, batch_id, tenant, created_at, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
)

// maxUniqueKeyLen is the VARCHAR(191) width of a MySQL key column.
const maxUniqueKeyLen = 191

// fitKey is key as a MySQL key column can hold it. A longer key is its
// SHA-256, so two long keys sharing their first 191 bytes are never cut off
// to one: unique keys on every dialect, and on MySQL step and event names. A
// key written the way a hash is stored is hashed as well, or it would be the
// long key whose hash it spells.
func fitKey(key string) string {
	if len(key) <= maxUniqueKeyLen && !strings.HasPrefix(key, "sha256:") {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (q *SQLQueue) insertSQL(job *Job) string {
	if job.UniqueKey == "" && job.BatchID == "" && job.Tenant == "" {
		// Omit unique_key, unique_key_orig, batch_id and tenant when unused:
		// they default to NULL on migrated tables and plain pushes continue
		// working on pre-v0.19 tables during upgrades.
		return q.rebind(`INSERT INTO tjo_jobs ` + insertPlainJobCols)
	}
	if job.UniqueKey == "" {
		return q.rebind(`INSERT INTO tjo_jobs ` + insertFullJobCols)
	}
	if q.dialect == DialectMySQL {
		// ON DUPLICATE KEY UPDATE id = id (not INSERT IGNORE) preserves errors
		// like truncation and lets us verify PK vs unique_key collisions when
		// RowsAffected == 0.
		return `INSERT INTO tjo_jobs ` + insertFullJobCols + ` ON DUPLICATE KEY UPDATE id = id`
	}
	return q.rebind(`INSERT INTO tjo_jobs ` + insertFullJobCols + ` ON CONFLICT (queue, unique_key) ` + activeUniquePredicate + ` DO NOTHING`)
}

func (q *SQLQueue) insertArgs(job *Job) ([]any, error) {
	payload, err := json.Marshal(job.Payload)
	if err != nil {
		return nil, err
	}

	// A delayed or retrying job is pending with a scheduled_at, which is also
	// how Park and Fail leave one. WithScheduledAt marks the job 'scheduled',
	// the in-memory queue's word for it, and stored as that the row matched no
	// claim: with a database, EnqueueIn and EnqueueAt enqueued jobs that never
	// ran.
	status := job.Status
	if status == "" || status == JobStatusScheduled || status == JobStatusRetrying {
		status = JobStatusPending
	}

	// UTC, every time that is bound. SQLite has no time type: the driver
	// stores the text of the value it is given, zone and all, and compares
	// text. NewJob and EnqueueIn use local time and the claim compares against
	// UTC, so east of Greenwich a job waited out its UTC offset before it ran,
	// and west of it a delayed job ran that much early.
	var scheduledAt any
	if job.ScheduledAt != nil {
		scheduledAt = job.ScheduledAt.UTC()
	}

	if job.UniqueKey == "" && job.BatchID == "" && job.Tenant == "" {
		return []any{
			job.ID, q.name, job.Type, int(job.Priority), string(payload),
			string(status), job.Attempts, job.MaxAttempts,
			scheduledAt, job.CreatedAt.UTC(), job.UpdatedAt.UTC(),
		}, nil
	}

	var uniqueKey any
	if job.UniqueKey != "" {
		uniqueKey = fitKey(job.UniqueKey)
	}
	var batchID any
	if job.BatchID != "" {
		batchID = job.BatchID
	}
	var tenantID any
	if job.Tenant != "" {
		tenantID = job.Tenant
	}

	return []any{
		job.ID, q.name, job.Type, int(job.Priority), string(payload),
		string(status), job.Attempts, job.MaxAttempts,
		scheduledAt, uniqueKey, uniqueKey, batchID, tenantID, job.CreatedAt.UTC(), job.UpdatedAt.UTC(),
	}, nil
}

type sqlQueryExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (q *SQLQueue) pushExec(ctx context.Context, execer sqlQueryExecer, job *Job) error {
	job.Deduplicated = false
	if err := stampTenant(ctx, job); err != nil {
		return err
	}
	args, err := q.insertArgs(job)
	if err != nil {
		return err
	}
	res, err := execer.ExecContext(ctx, q.insertSQL(job), args...)
	if err != nil {
		return err
	}
	if job.UniqueKey == "" {
		return nil
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if q.dialect == DialectMySQL {
		return q.settleMySQLUnique(ctx, execer, job, n)
	}
	job.Deduplicated = n == 0
	return nil
}

// settleMySQLUnique decides what ON DUPLICATE KEY UPDATE id = id did.
//
// Its row count answers that only in part. 0 is "not inserted" in every mode,
// but 1 is "inserted" only by default: with clientFoundRows=true MySQL counts
// the duplicate it found as affected too, and a push the unique key turned
// away reported Deduplicated=false (#439). And a conflict on the primary key
// is absorbed like one on the unique key, where it should be an error. So the
// row decides: ours, carrying our key, is an insert; none is a deduplication;
// another job's under our id is a duplicate id.
func (q *SQLQueue) settleMySQLUnique(ctx context.Context, execer sqlQueryExecer, job *Job, n int64) error {
	var (
		queue string
		key   sql.NullString
	)
	err := execer.QueryRowContext(ctx,
		`SELECT queue, unique_key_orig FROM tjo_jobs WHERE id = ?`, job.ID).Scan(&queue, &key)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		job.Deduplicated = true
		return nil
	case err != nil:
		return err
	case n == 0, queue != q.name, key.String != fitKey(job.UniqueKey):
		return fmt.Errorf("jobs: duplicate job id %q", job.ID)
	}
	return nil
}

// Push enqueues a job on its own connection.
//
// Prefer PushTx whenever the job exists because of a database write. This is
// for the cases where it genuinely does not.
func (q *SQLQueue) Push(job *Job) error {
	return q.pushExec(context.Background(), q.db, job)
}

// PushTx enqueues a job inside the caller's transaction.
func (q *SQLQueue) PushTx(ctx context.Context, tx *sql.Tx, job *Job) error {
	return q.pushExec(ctx, tx, job)
}

// TryPop claims one job, or returns ErrNoJob.
//
// Claiming is exclusive: two workers calling this concurrently never receive
// the same job. Postgres and MySQL get that from SELECT ... FOR UPDATE SKIP
// LOCKED. SQLite has no SKIP LOCKED, so the claim is an UPDATE that names the
// row it is taking and checks it actually took it -- serialised by SQLite's
// single writer, which is the same guarantee arrived at differently.
//
// workerID says who is asking and is for whoever reads the table. The claim
// itself is recorded under a token made here, new for every claim, and the job
// carries it: Complete, Fail and Park apply only while the row still holds
// that token. A worker's name cannot do that job. Names repeat, across
// processes ("default-worker-1" exists in every instance) and across claims by
// one worker, and a write fenced on a name that repeats is not fenced.
//
// A claim is not interrupted halfway. ctx is honoured before it starts; once
// it has started it runs to its end under a deadline of its own. The claim
// used to run under ctx, and a deadline or a cancellation landing while the
// statement was in flight left the row claimed in the database and an error in
// the caller's hands: claimed by nobody, an attempt spent, and out of the
// queue until LockTimeout. Every worker being stopped is a Pop being cancelled,
// so every shutdown could strand a job per worker.
//
// A row whose JSON payload cannot be decoded as a JSON object is marked failed
// (with the decode error in last_error and unique_key cleared) before reaching
// the processor, and TryPop advances to the next due job up to maxPoisonPerPop
// rows per call before yielding ErrNoJob (#364). Because the processor never
// runs those rows, job-failure event listeners and processor error hooks are
// not invoked for them; they appear as failed in the ops dashboard from the
// tjo_jobs table.
func (q *SQLQueue) TryPop(ctx context.Context, workerID string) (*Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimTimeout)
	defer cancel()

	// The claim is stamped with now, so its lease is counted from here, on
	// the wall clock as well for the worker that keeps it (#292). q.clock
	// may be a test's.
	leased := time.Now()
	now := q.clock()
	if err := q.sweepIfDue(ctx, now); err != nil {
		return nil, err
	}

	normalizedLegacy := false
	for poisoned := 0; ; {
		token := workerID + "/" + generateJobID()
		job, err := q.claimOnce(ctx, token, now)

		if errors.Is(err, ErrNoJob) && !normalizedLegacy {
			normalizedLegacy = true
			moved, normErr := q.normalizeLegacyStatusesIfAny(ctx)
			if normErr != nil {
				return nil, normErr
			}
			if moved > 0 {
				job, err = q.claimOnce(ctx, token, now)
			}
		}

		switch {
		case err == nil:
			job.lease, job.leased = token, leased
			return job, nil
		case errors.Is(err, errPoisonPayload):
			poisoned++
			if poisoned >= maxPoisonPerPop {
				slog.Error("jobs: hit poison-payload limit in TryPop, yielding",
					"queue", q.name, "failed", poisoned)
				return nil, ErrNoJob
			}
			if ctx.Err() != nil {
				slog.Error("jobs: claim deadline reached while draining poison payloads, yielding",
					"queue", q.name, "failed", poisoned)
				return nil, ErrNoJob
			}
			continue
		case errors.Is(err, ErrNoJob):
			return nil, err
		}

		// An error does not say the claim was not made: a commit can be applied
		// and its answer lost. Nobody will ever hold this token, so whatever it
		// claimed goes back.
		q.unclaim(token)
		return nil, err
	}
}

func (q *SQLQueue) claimOnce(ctx context.Context, token string, now time.Time) (*Job, error) {
	if q.dialect == DialectSQLite {
		return q.claimSQLite(ctx, token, now)
	}
	return q.claimSkipLocked(ctx, token, now)
}

// claimTimeout bounds a claim that no longer answers to its caller's context.
const claimTimeout = 10 * time.Second

// maxPoisonPerPop caps how many undecodable rows one TryPop call fails before
// yielding ErrNoJob so a flood of corrupt rows cannot tie up a worker for the
// full claimTimeout (#364).
const maxPoisonPerPop = 100

// errPoisonPayload is returned internally by claimSkipLocked / claimSQLite
// once a row with an undecodable JSON payload has been permanently marked
// failed, telling TryPop to continue to the next row without calling unclaim.
var errPoisonPayload = errors.New("jobs: undecodable payload marked failed")

// giveBack is the SET clause that returns a claimed job to the queue as if it
// had not been claimed: waiting, unlocked, and with the attempt the claim
// counted given back. scheduled_at is left alone, since the job was due when
// it was claimed.
const giveBack = `status = 'pending', locked_at = NULL, locked_by = NULL,
	attempts = CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END, updated_at = ?`

// unclaim undoes a claim whose job never reached a caller. Best effort: if the
// database cannot be reached now either, the row waits out LockTimeout, which
// is what it would have done anyway.
func (q *SQLQueue) unclaim(token string) {
	ctx, cancel := context.WithTimeout(context.Background(), claimTimeout)
	defer cancel()

	_, _ = q.db.ExecContext(ctx, q.rebind(
		`UPDATE tjo_jobs SET `+giveBack+` WHERE queue = ? AND status = 'running' AND locked_by = ?`),
		q.clock(), q.name, token)
}

// sweepIfDue returns expired claims to the queue, at most once per sweepEvery
// in this process.
func (q *SQLQueue) sweepIfDue(ctx context.Context, now time.Time) error {
	every := min(q.LockTimeout/3, maxSweepEvery)

	q.sweepMu.Lock()
	due := q.swept.IsZero() || now.Sub(q.swept) >= every
	if due {
		q.swept = now
	}
	q.sweepMu.Unlock()

	if !due {
		return nil
	}
	if err := q.sweep(ctx, now); err != nil {
		// Not swept after all, so the next claim tries again.
		q.sweepMu.Lock()
		q.swept = time.Time{}
		q.sweepMu.Unlock()
		return err
	}
	return nil
}

// maxSweepEvery caps the interval between sweeps, so that a long LockTimeout
// does not also mean a long wait between a claim expiring and its job being
// back in the queue.
const maxSweepEvery = 15 * time.Second

// sweep puts every job on this queue whose claim has expired back in the
// queue: a worker took it and has not been heard from for LockTimeout.
//
// This is the recovery path, and it used to be half of the claim's WHERE
// clause: waiting, OR running with a stale lock. That OR is what made SQLite,
// which has no statistics until someone runs ANALYZE, give up on the status
// column of the index and walk every row of the queue, settled ones included:
// 57 ms a poll at 200,000 completed rows, from every idle worker, every
// second. On its own the recovery is one indexed UPDATE over the handful of
// rows that are running, and the claim is left with a plain IN.
//
// Which rows are expired is decided row by row, by the age of the claim at the
// moment of the sweep. It is not decided by when a sweep last ran, and not by
// when this process started: a claim made before either may be held by a
// worker in another instance that is extending it right now.
//
// The attempt the lost worker spent stays spent, and a job with none left
// fails here instead of going back. Recovery used to hand an expired claim to
// the next worker whatever its count said, so a job enqueued with one attempt
// ran a second time after a crash, a third after the next, and a job that
// killed its worker (out of memory, say) did so on every instance in turn, for
// good. An abandoned run may have done its work before it died. Whoever wrote
// max_attempts = 1 said not to try that twice unasked, so the row is left at
// 'failed' with the reason, where an operator can see it and retry it.
func (q *SQLQueue) sweep(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-q.LockTimeout)

	// Check with an indexed read first so idle sweeps on SQLite do not acquire
	// the database's single write lock when no running claim has expired.
	var expired int
	err := q.db.QueryRowContext(ctx, q.rebind(
		`SELECT 1 FROM tjo_jobs WHERE queue = ? AND status = 'running' AND locked_at < ? LIMIT 1`),
		q.name, cutoff).Scan(&expired)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		// If a batch tracker is attached, fail any permanently abandoned batch
		// jobs individually (fenced on status='running' AND locked_at < ?) so
		// concurrent sweeps only report each abandoned job once.
		if q.batches != nil {
			rows, qerr := q.db.QueryContext(ctx, q.rebind(
				`SELECT id, batch_id FROM tjo_jobs
				 WHERE queue = ? AND status = 'running' AND locked_at < ?
				   AND attempts >= max_attempts AND batch_id IS NOT NULL`),
				q.name, cutoff)
			if qerr != nil {
				return qerr
			}
			type abandonedBatchJob struct{ id, batchID string }
			var batchJobs []abandonedBatchJob
			for rows.Next() {
				var item abandonedBatchJob
				if err := rows.Scan(&item.id, &item.batchID); err != nil {
					rows.Close()
					return err
				}
				batchJobs = append(batchJobs, item)
			}
			// Rows that ended on an error are not all of them, and the
			// UPDATE below fails every abandoned job, so one not settled
			// here would leave its batch waiting for ever.
			err := rows.Err()
			if cerr := rows.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			for _, item := range batchJobs {
				if err := q.settleAbandonedBatchJob(ctx, item.id, item.batchID, cutoff, now); err != nil {
					return err
				}
			}
		}

		if _, err := q.db.ExecContext(ctx, q.rebind(
			`UPDATE tjo_jobs SET
				status = CASE WHEN attempts >= max_attempts THEN 'failed' ELSE 'pending' END,
				last_error = CASE WHEN attempts >= max_attempts THEN ? ELSE last_error END,
				unique_key = CASE WHEN attempts >= max_attempts THEN NULL ELSE unique_key END,
				locked_at = NULL, locked_by = NULL, updated_at = ?
			 WHERE queue = ? AND status = 'running' AND locked_at < ?`),
			abandoned, now, q.name, cutoff); err != nil {
			return err
		}
	}

	// On MySQL/MariaDB (which lack partial unique indexes), an older binary
	// during a rolling deploy marks rows completed/failed without clearing
	// unique_key. Guard with an indexed read on (queue, unique_key) so normal
	// sweeps skip settled rows without taking unnecessary write locks.
	if q.dialect == DialectMySQL {
		if err := q.clearStaleUniqueKeysIfAny(ctx); err != nil {
			return err
		}
	}

	// During a rolling deploy, an older binary still writes 'retrying' (or
	// 'scheduled'). Check with an indexed read first so idle sweeps on SQLite
	// do not take a write lock once the deploy is done.
	_, err = q.normalizeLegacyStatusesIfAny(ctx)
	return err
}

func (q *SQLQueue) clearStaleUniqueKeysIfAny(ctx context.Context) error {
	var found int
	err := q.db.QueryRowContext(ctx,
		`SELECT 1 FROM tjo_jobs WHERE queue = ? AND unique_key IS NOT NULL AND status IN ('completed', 'failed') LIMIT 1`,
		q.name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = q.db.ExecContext(ctx,
		`UPDATE tjo_jobs SET unique_key = NULL WHERE queue = ? AND unique_key IS NOT NULL AND status IN ('completed', 'failed')`,
		q.name)
	return err
}

// normalizeLegacyStatuses rewrites legacy waiting statuses ('retrying' and
// 'scheduled') to 'pending' on this queue, preserving scheduled_at, attempts
// and last_error.
func (q *SQLQueue) normalizeLegacyStatuses(ctx context.Context) (int64, error) {
	res, err := q.db.ExecContext(ctx, q.rebind(
		`UPDATE tjo_jobs SET status = 'pending' WHERE queue = ? AND status IN ('retrying', 'scheduled')`),
		q.name)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, nil
}

// normalizeLegacyStatusesIfAny checks with an indexed read whether any row on
// this queue sits at a legacy waiting status before issuing an UPDATE, so idle
// polling on SQLite does not take a write lock when no legacy rows exist.
func (q *SQLQueue) normalizeLegacyStatusesIfAny(ctx context.Context) (int64, error) {
	var found int
	err := q.db.QueryRowContext(ctx, q.rebind(
		`SELECT 1 FROM tjo_jobs WHERE queue = ? AND status IN ('retrying', 'scheduled') LIMIT 1`),
		q.name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return q.normalizeLegacyStatuses(ctx)
}

// abandoned is the last_error of a job that failed because its worker
// disappeared on its last attempt.
const abandoned = "abandoned: the worker running this job stopped extending its claim, and the job has no attempts left"

// nextJob is the FROM, WHERE, ORDER BY and LIMIT shared by both claim
// strategies: this queue, waiting, due to run, best first.
//
// One claimable status ('pending') matching claimIndex (queue, status,
// priority DESC, created_at ASC) lets all three databases walk the index in
// claim order and stop at the first unlocked due row without sorting waiting
// rows. Rows left at 'retrying' or 'scheduled' by an older binary are folded
// into 'pending' by Migrate, sweep and the empty-claim fallback.
const nextJob = `FROM tjo_jobs
	WHERE queue = ? AND status = 'pending'
	  AND (scheduled_at IS NULL OR scheduled_at <= ?)
	ORDER BY priority DESC, created_at ASC
	LIMIT 1`

// waiting is every status a job can have while waiting in the queue, including
// legacy values that may still exist during a rolling deploy from an older
// binary.
const waiting = `('pending', 'retrying', 'scheduled')`

func (q *SQLQueue) claimSkipLocked(ctx context.Context, token string, now time.Time) (*Job, error) {
	// READ COMMITTED, which is Postgres's default and not MySQL's. Under
	// REPEATABLE READ InnoDB locks the gaps of the index range the SELECT
	// scans as well as the row it takes, and concurrent claims and settles
	// deadlock on those.
	tx, err := q.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(ctx, q.rebind(
		`SELECT id, type, payload, attempts, max_attempts, batch_id, tenant `+nextJob+` FOR UPDATE SKIP LOCKED`), q.name, now)

	job, decodeErr, err := q.scanClaimRow(row)
	if err != nil {
		return nil, err
	}
	if decodeErr != nil {
		// Fail the corrupt row inside the same claim transaction so it cannot
		// block the queue (#364). Include AND status = 'pending' as a CAS guard
		// alongside the row lock.
		res, err := tx.ExecContext(ctx, q.rebind(
			`UPDATE tjo_jobs
			 SET status = 'failed', unique_key = NULL, locked_at = NULL, locked_by = NULL,
			     attempts = attempts + 1, last_error = ?, updated_at = ?
			 WHERE id = ? AND status = 'pending'`),
			decodeErr.Error(), now, job.ID)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, errPoisonPayload
		}
		var plan batchSettlePlan
		if q.batches != nil && job.BatchID != "" {
			plan, err = q.batches.settleInTx(ctx, tx, job.BatchID, true, decodeErr, now)
			if err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(); err != nil {
			plan.cancelLocalCatch()
			return nil, err
		}
		if q.batches != nil && job.BatchID != "" {
			q.batches.runInProcessHooks(plan)
		}
		slog.Error("jobs: undecodable payload, marked failed",
			"queue", q.name, "job", job.ID, "type", job.Type, "error", decodeErr)
		return nil, errPoisonPayload
	}

	if _, err := tx.ExecContext(ctx, q.rebind(
		`UPDATE tjo_jobs SET status = 'running', locked_at = ?, locked_by = ?, attempts = attempts + 1, wake_requested = FALSE, updated_at = ?
		 WHERE id = ?`), now, token, now, job.ID); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	job.Attempts++
	job.Status = JobStatusRunning
	return job, nil
}

func (q *SQLQueue) claimSQLite(ctx context.Context, token string, now time.Time) (*Job, error) {
	// Check with an indexed read before issuing UPDATE so idle workers polling
	// an empty queue do not take SQLite's write lock and contend with a running
	// worker's Extend or Complete (#190).
	var id string
	switch err := q.db.QueryRowContext(ctx, `SELECT id `+nextJob, q.name, now).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNoJob
	case err != nil:
		return nil, err
	}

	// One statement: pick the row, take it and read it, so two callers cannot
	// both see it as claimable. SQLite serialises writers, so whichever UPDATE
	// runs second matches nothing (or claims the next due row).
	//
	// RETURNING, where this used to be an UPDATE and then a SELECT of the row
	// just claimed. Between the two the claim was made and not yet in anyone's
	// hands, and an error there left it that way.
	row := q.db.QueryRowContext(ctx,
		`UPDATE tjo_jobs
		 SET status = 'running', locked_at = ?, locked_by = ?, attempts = attempts + 1, wake_requested = FALSE, updated_at = ?
		 WHERE id = (SELECT id `+nextJob+`)
		 RETURNING id, type, payload, attempts, max_attempts, batch_id, tenant`, now, token, now, q.name, now)

	job, decodeErr, err := q.scanClaimRow(row)
	if err != nil {
		return nil, err
	}
	if decodeErr != nil {
		// The claim already committed under token; settle the row as failed
		// through the fenced path (and batch settlement when applicable) so it
		// does not go back to the head of the queue (#364).
		job.lease = token
		if q.batches != nil && job.BatchID != "" {
			if err := q.settleBatchJob(ctx, job, true, decodeErr, now); err != nil {
				return nil, err
			}
		} else {
			if err := q.fenced(ctx, job,
				`status = 'failed', unique_key = NULL, locked_at = NULL, locked_by = NULL, last_error = ?, updated_at = ?`,
				decodeErr.Error(), now); err != nil {
				return nil, err
			}
		}
		slog.Error("jobs: undecodable payload, marked failed",
			"queue", q.name, "job", job.ID, "type", job.Type, "error", decodeErr)
		return nil, errPoisonPayload
	}
	job.Status = JobStatusRunning
	return job, nil
}

func (q *SQLQueue) scanClaim(row *sql.Row) (*Job, error) {
	job, decodeErr, err := q.scanClaimRow(row)
	if err != nil {
		return nil, err
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	return job, nil
}

func (q *SQLQueue) scanClaimRow(row *sql.Row) (*Job, error, error) {
	var (
		id, jobType, payload string
		attempts, maxAtt     int
		batchID, tenantID    sql.NullString
	)
	switch err := row.Scan(&id, &jobType, &payload, &attempts, &maxAtt, &batchID, &tenantID); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil, ErrNoJob
	case err != nil:
		return nil, nil, err
	}

	job := &Job{
		ID:          id,
		Type:        jobType,
		Queue:       q.name,
		Attempts:    attempts,
		MaxAttempts: maxAtt,
		BatchID:     batchID.String,
		Tenant:      tenantID.String,
	}
	if err := json.Unmarshal([]byte(payload), &job.Payload); err != nil {
		return job, fmt.Errorf("jobs: payload of %s: %w", id, err), nil
	}
	return job, nil, nil
}

// fenced runs an UPDATE that applies only while job's row is still claimed
// under the token job was handed out with, and reports ErrLeaseLost when it is
// not.
//
// Every write a worker makes to a job it holds goes through here. They used to
// name the row by id alone, so a worker whose claim had expired mid-job, and
// whose job another worker had since taken and finished, could still write its
// own verdict over the result: a late Fail turned a completed row back into
// 'retrying', and the job ran again.
//
// The fence is also what makes a retried write safe. If the first try was
// applied and its answer lost, the second finds the token gone and changes
// nothing, so Park's and Release's attempts - 1 cannot be applied twice.
func (q *SQLQueue) fenced(ctx context.Context, job *Job, set string, args ...any) error {
	if job.lease == "" {
		// Not a job this queue handed out, so there is no claim to hold.
		return ErrLeaseLost
	}

	query := q.rebind(`UPDATE tjo_jobs SET ` + set + ` WHERE id = ? AND status = 'running' AND locked_by = ?`)
	args = append(args, job.ID, job.lease)

	// Tried again when it fails, whatever the failure. The databases refuse a
	// write for reasons that have nothing to do with it: MySQL picks a
	// deadlock victim (error 1213) among workers settling and claiming at the
	// same moment, SQLite gives up waiting for its one writer. A settle that
	// stopped there left the row claimed, and a job that had finished ran
	// again once its lock went stale. Trying again is safe for the reason
	// above, so there is no list of error codes to keep per driver.
	var failed error
	for try := 0; ; try++ {
		res, err := q.db.ExecContext(ctx, query, args...)
		if err == nil {
			n, err := res.RowsAffected()
			switch {
			case err != nil:
				return err
			case n > 0:
				return nil
			case failed != nil:
				// Either the claim is gone, or the try that failed had been
				// applied after all. The row is right in both cases; which
				// one it was cannot be told from here.
				return fmt.Errorf("%w (an earlier try failed: %v)", ErrLeaseLost, failed)
			default:
				return ErrLeaseLost
			}
		}

		failed = err
		if try == settleRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(10<<try) * time.Millisecond):
		}
	}
}

// settleRetries is how many more times a refused write is tried: after 10, 20,
// 40, 80 and 160 ms, a third of a second in all.
const settleRetries = 5

// Lease is how long a claim lasts when it is not extended: LockTimeout.
func (q *SQLQueue) Lease() time.Duration { return q.LockTimeout }

// Extend renews the claim on a job for another LockTimeout from now.
// ErrLeaseLost if the claim is gone.
//
// Worker calls this while a handler runs, which is what lets LockTimeout be
// short enough to recover from a crash promptly without being shorter than
// the job.
func (q *SQLQueue) Extend(ctx context.Context, job *Job) error {
	err := q.fenced(ctx, job, `locked_at = ?`, q.clock())
	if !errors.Is(err, ErrLeaseLost) || job.lease == "" {
		return err
	}

	// No row changed, which is not yet no row held. MySQL reports rows
	// changed rather than rows matched, and a table from before DATETIME(6)
	// keeps whole seconds, so two extensions in one second change nothing.
	// Calling that a lost claim would cancel a handler that still holds its
	// job, so ask.
	var held int
	switch err := q.db.QueryRowContext(ctx, q.rebind(
		`SELECT 1 FROM tjo_jobs WHERE id = ? AND status = 'running' AND locked_by = ?`),
		job.ID, job.lease).Scan(&held); {
	case err == nil:
		return nil
	case errors.Is(err, sql.ErrNoRows):
		return ErrLeaseLost
	default:
		return err
	}
}

// Release gives a claimed job back to the queue, due now and with the attempt
// the claim counted given back. ErrLeaseLost if the claim is gone.
func (q *SQLQueue) Release(ctx context.Context, job *Job) error {
	return q.fenced(ctx, job, giveBack, q.clock())
}

// Complete marks a claimed job done. ErrLeaseLost if the claim is gone.
func (q *SQLQueue) Complete(ctx context.Context, job *Job) error {
	now := q.clock()
	if q.batches != nil && job.BatchID != "" {
		return q.settleBatchJob(ctx, job, false, nil, now)
	}
	return q.fenced(ctx, job,
		`status = 'completed', unique_key = NULL, locked_at = NULL, locked_by = NULL, updated_at = ?`, now)
}

// Fail records a failure, scheduling a retry while attempts remain and moving
// the job to failed once they do not. ErrLeaseLost if the claim is gone.
//
// Backoff is exponential from one second, capped at an hour. Retrying
// immediately is how a queue turns one broken downstream into a denial of
// service against it.
func (q *SQLQueue) Fail(ctx context.Context, job *Job, cause error) error {
	now := q.clock()

	if job.Attempts >= job.MaxAttempts {
		if q.batches != nil && job.BatchID != "" {
			return q.settleBatchJob(ctx, job, true, cause, now)
		}
		return q.fenced(ctx, job,
			`status = 'failed', unique_key = NULL, locked_at = NULL, locked_by = NULL, last_error = ?, updated_at = ?`,
			cause.Error(), now)
	}

	backoff := time.Duration(1<<uint(min(job.Attempts, 12))) * time.Second
	if backoff > time.Hour {
		backoff = time.Hour
	}

	return q.fenced(ctx, job,
		`status = 'pending', locked_at = NULL, locked_by = NULL,
		 scheduled_at = ?, last_error = ?, updated_at = ?`,
		now.Add(backoff), cause.Error(), now)
}

func (q *SQLQueue) beginSettleTx(ctx context.Context) (*sql.Tx, error) {
	if q.dialect == DialectSQLite {
		return q.db.BeginTx(ctx, nil)
	}
	return q.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// settleBatchJob runs the fenced terminal job UPDATE, the batch counter update,
// Catch/Finish claims, and any durable CatchJob/ThenJob/FinallyJob PushTx in
// ONE SQL transaction. Retrying on transient DB errors is safe because the
// fenced UPDATE applies at most once; in-process callbacks run after commit
// under their own context so settleTimeout never cancels or sticks a batch.
func (q *SQLQueue) settleBatchJob(ctx context.Context, job *Job, failed bool, cause error, now time.Time) error {
	if job.lease == "" {
		return ErrLeaseLost
	}

	var (
		jobQuery string
		jobArgs  []any
	)
	if failed {
		jobQuery = q.rebind(`UPDATE tjo_jobs SET status = 'failed', unique_key = NULL, locked_at = NULL, locked_by = NULL, last_error = ?, updated_at = ? WHERE id = ? AND status = 'running' AND locked_by = ?`)
		jobArgs = []any{cause.Error(), now, job.ID, job.lease}
	} else {
		jobQuery = q.rebind(`UPDATE tjo_jobs SET status = 'completed', unique_key = NULL, locked_at = NULL, locked_by = NULL, updated_at = ? WHERE id = ? AND status = 'running' AND locked_by = ?`)
		jobArgs = []any{now, job.ID, job.lease}
	}

	var firstErr error
	for try := 0; ; try++ {
		plan, err := q.trySettleBatchTx(ctx, jobQuery, jobArgs, job.BatchID, failed, cause, now)
		if err == nil {
			q.batches.runInProcessHooks(plan)
			return nil
		}
		if errors.Is(err, ErrLeaseLost) {
			if firstErr != nil {
				return fmt.Errorf("%w (an earlier try failed: %v)", ErrLeaseLost, firstErr)
			}
			return ErrLeaseLost
		}
		if firstErr == nil {
			firstErr = err
		}
		if try == settleRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(10<<try) * time.Millisecond):
		}
	}
}

func (q *SQLQueue) trySettleBatchTx(ctx context.Context, jobQuery string, jobArgs []any, batchID string, failed bool, cause error, now time.Time) (batchSettlePlan, error) {
	tx, err := q.beginSettleTx(ctx)
	if err != nil {
		return batchSettlePlan{}, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, jobQuery, jobArgs...)
	if err != nil {
		return batchSettlePlan{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return batchSettlePlan{}, err
	}
	if n == 0 {
		return batchSettlePlan{}, ErrLeaseLost
	}

	plan, err := q.batches.settleInTx(ctx, tx, batchID, failed, cause, now)
	if err != nil {
		return batchSettlePlan{}, err
	}

	if err := tx.Commit(); err != nil {
		plan.cancelLocalCatch()
		return batchSettlePlan{}, err
	}
	if q.afterBatchCommit != nil {
		if err := q.afterBatchCommit(batchID); err != nil {
			plan.cancelLocalCatch()
			return batchSettlePlan{}, err
		}
	}
	return plan, nil
}

func (q *SQLQueue) settleAbandonedBatchJob(ctx context.Context, jobID, batchID string, cutoff, now time.Time) error {
	jobQuery := q.rebind(
		`UPDATE tjo_jobs SET status = 'failed', last_error = ?, unique_key = NULL,
		 locked_at = NULL, locked_by = NULL, updated_at = ?
		 WHERE id = ? AND status = 'running' AND locked_at < ?`)
	jobArgs := []any{abandoned, now, jobID, cutoff}

	for try := 0; ; try++ {
		plan, err := q.trySettleBatchTx(ctx, jobQuery, jobArgs, batchID, true, errors.New(abandoned), now)
		if err == nil {
			q.batches.runInProcessHooks(plan)
			return nil
		}
		if errors.Is(err, ErrLeaseLost) {
			return nil
		}
		if try == settleRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(10<<try) * time.Millisecond):
		}
	}
}

// Park suspends a claimed job until a later time, releasing the lock.
// ErrLeaseLost if the claim is gone.
//
// The attempt the claim counted is given back. Parking is waiting, not
// failing, and a workflow that sleeps between steps would otherwise exhaust
// max_attempts by doing exactly what it was written to do.
//
// A Notify that arrived while the job was running could not wake it, there
// being nothing parked yet, so it set wake_requested instead. Park honours
// that by making the job due now rather than at until: the event is already
// stored, and the run that follows reads it. Without this the webhook that
// lands between WaitForEvent's look and this Park, the usual moment for a
// payment provider's answer, waited out the whole WaitPoll, 24 hours by
// default (#349). scheduled_at is assigned before wake_requested is cleared,
// because MySQL evaluates SET from left to right.
func (q *SQLQueue) Park(ctx context.Context, job *Job, until time.Time) error {
	now := q.clock()
	return q.fenced(ctx, job,
		`status = 'pending', scheduled_at = CASE WHEN wake_requested THEN `+timeParam(q.dialect)+` ELSE `+timeParam(q.dialect)+` END, wake_requested = FALSE,
		 locked_at = NULL, locked_by = NULL,
		 attempts = CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END, updated_at = ?`,
		now, until.UTC(), now)
}

// timeParam is a time placeholder that keeps its type inside CASE, where
// PostgreSQL otherwise takes an untyped parameter for text.
func timeParam(d Dialect) string {
	if d == DialectPostgres {
		return "CAST(? AS TIMESTAMPTZ)"
	}
	return "?"
}

// Size reports how many jobs are waiting to run.
func (q *SQLQueue) Size() int {
	var n int
	_ = q.db.QueryRow(q.rebind(
		`SELECT COUNT(*) FROM tjo_jobs WHERE queue = ? AND status IN `+waiting), q.name).Scan(&n)
	return n
}

// CountByStatus reports how many jobs are in the given state.
//
// Retrying jobs are stored at status 'pending' with attempts > 0 so claims
// scan one status in index order. Both JobStatusRetrying and JobStatusPending
// reflect that distinction while still counting legacy 'retrying' rows written
// by an older binary during a rolling deploy.
func (q *SQLQueue) CountByStatus(status JobStatus) int {
	var (
		n     int
		query string
		args  []any
	)
	switch status {
	case JobStatusRetrying:
		// Top-level status IN keeps the planner on the (queue, status) index
		// prefix rather than scanning settled rows on SQLite.
		query = `SELECT COUNT(*) FROM tjo_jobs WHERE queue = ? AND status IN ('pending', 'retrying') AND (status = 'retrying' OR attempts > 0)`
		args = []any{q.name}
	case JobStatusPending:
		query = `SELECT COUNT(*) FROM tjo_jobs WHERE queue = ? AND status = 'pending' AND attempts = 0`
		args = []any{q.name}
	default:
		query = `SELECT COUNT(*) FROM tjo_jobs WHERE queue = ? AND status = ?`
		args = []any{q.name, string(status)}
	}
	_ = q.db.QueryRow(q.rebind(query), args...).Scan(&n)
	return n
}

// Snapshot is one job as an operator sees it.
type Snapshot struct {
	ID          string
	Type        string
	Status      JobStatus
	Attempts    int
	MaxAttempts int
	ScheduledAt *time.Time
	LastError   string
	UpdatedAt   time.Time
}

// Recent returns jobs in a status, newest first.
//
// For a dashboard: "which jobs failed and why" is the first question anyone
// asks of a queue, and until now the only way to answer it was to open a SQL
// client.
func (q *SQLQueue) Recent(ctx context.Context, status JobStatus, limit int) ([]Snapshot, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	var (
		query string
		args  []any
	)
	switch status {
	case JobStatusRetrying:
		query = `SELECT id, type, status, attempts, max_attempts, scheduled_at, last_error, updated_at
		 FROM tjo_jobs WHERE queue = ? AND status IN ('pending', 'retrying') AND (status = 'retrying' OR attempts > 0)
		 ORDER BY updated_at DESC LIMIT ?`
		args = []any{q.name, limit}
	case JobStatusPending:
		query = `SELECT id, type, status, attempts, max_attempts, scheduled_at, last_error, updated_at
		 FROM tjo_jobs WHERE queue = ? AND status = 'pending' AND attempts = 0
		 ORDER BY updated_at DESC LIMIT ?`
		args = []any{q.name, limit}
	default:
		query = `SELECT id, type, status, attempts, max_attempts, scheduled_at, last_error, updated_at
		 FROM tjo_jobs WHERE queue = ? AND status = ? ORDER BY updated_at DESC LIMIT ?`
		args = []any{q.name, string(status), limit}
	}

	rows, err := q.db.QueryContext(ctx, q.rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Snapshot
	for rows.Next() {
		var (
			s         Snapshot
			statusIn  string
			scheduled sql.NullTime
			lastError sql.NullString
		)
		if err := rows.Scan(&s.ID, &s.Type, &statusIn, &s.Attempts, &s.MaxAttempts,
			&scheduled, &lastError, &s.UpdatedAt); err != nil {
			return nil, err
		}
		s.Status = JobStatus(statusIn)
		if status == JobStatusRetrying {
			s.Status = JobStatusRetrying
		}
		s.LastError = lastError.String
		if scheduled.Valid {
			t := scheduled.Time
			s.ScheduledAt = &t
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Retry puts a failed job back in the queue, due now, with its attempts reset
// and its original unique_key restored.
//
// For a job belonging to a batch, Retry atomically re-increments pending_jobs
// (and decrements failed_jobs) while the batch is still unfinished, and refuses
// the retry if the batch has already finished.
//
// Only a failed job: retrying one that is running would let two workers hold
// the same job, and the recovery path for a stalled worker is the lock timeout
// rather than a button.
func (q *SQLQueue) Retry(ctx context.Context, jobID string) error {
	now := q.clock()
	tx, err := q.beginSettleTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	selectQuery := `SELECT status, batch_id FROM tjo_jobs WHERE id = ? AND queue = ?`
	if q.dialect != DialectSQLite {
		selectQuery += ` FOR UPDATE`
	}
	var (
		status  string
		batchID sql.NullString
	)
	if err := tx.QueryRowContext(ctx, q.rebind(selectQuery), jobID, q.name).Scan(&status, &batchID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("jobs: %s is not a failed job", jobID)
		}
		return err
	}
	if status != string(JobStatusFailed) {
		return fmt.Errorf("jobs: %s is not a failed job", jobID)
	}

	if batchID.Valid && batchID.String != "" {
		res, err := tx.ExecContext(ctx, q.rebind(
			`UPDATE tjo_job_batches
			 SET pending_jobs = pending_jobs + 1,
			     failed_jobs = CASE WHEN failed_jobs > 0 THEN failed_jobs - 1 ELSE 0 END,
			     updated_at = ?
			 WHERE id = ? AND finished_at IS NULL`),
			now, batchID.String)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("jobs: cannot retry %s: batch %s has already finished", jobID, batchID.String)
		}
	}

	res, err := tx.ExecContext(ctx, q.rebind(
		`UPDATE tjo_jobs
		 SET status = 'pending', attempts = 0, unique_key = unique_key_orig,
		     scheduled_at = ?, locked_at = NULL, locked_by = NULL, updated_at = ?
		 WHERE id = ? AND queue = ? AND status = 'failed'`),
		now, now, jobID, q.name)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("jobs: %s is not a failed job", jobID)
	}
	return tx.Commit()
}

// Discard deletes a failed job belonging to this queue.
func (q *SQLQueue) Discard(ctx context.Context, jobID string) error {
	res, err := q.db.ExecContext(ctx, q.rebind(
		`DELETE FROM tjo_jobs WHERE id = ? AND queue = ? AND status = 'failed'`), jobID, q.name)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("jobs: %s is not a failed job", jobID)
	}
	return nil
}

// Oldest returns how long the oldest waiting job has been waiting.
//
// The number that matters. Queue depth says how much work there is; this says
// whether it is being done, and a depth of ten with an oldest of four hours is
// a stopped worker rather than a busy one.
func (q *SQLQueue) Oldest(ctx context.Context) (time.Duration, error) {
	// ORDER BY ... LIMIT 1 rather than MIN(created_at), which looks like the
	// same query and is not: SQLite applies a column's type affinity to a
	// column reference and not to an expression, so MIN() over a DATETIME comes
	// back as text, the scan into a time fails, and the panel showed a dash
	// while three jobs sat in the queue.
	var created sql.NullTime
	err := q.db.QueryRowContext(ctx, q.rebind(
		`SELECT created_at FROM tjo_jobs WHERE queue = ? AND status IN `+waiting+`
		 ORDER BY created_at ASC LIMIT 1`),
		q.name).Scan(&created)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, err
	case !created.Valid:
		return 0, nil
	}
	return time.Since(created.Time), nil
}

// Clear removes every job on this queue.
func (q *SQLQueue) Clear() error {
	_, err := q.db.Exec(q.rebind(`DELETE FROM tjo_jobs WHERE queue = ?`), q.name)
	return err
}

// Pop blocks until a job is available or ctx is done, satisfying Queue.
//
// Polling rather than listening: LISTEN/NOTIFY is Postgres-only and this has to
// work on three databases. A second of latency on a background job is not worth
// a dialect-specific code path.
func (q *SQLQueue) Pop(ctx context.Context) (*Job, error) {
	t := time.NewTicker(time.Second)
	defer t.Stop()

	for {
		// A job, when there is one, even if ctx ended while it was being
		// claimed. The caller holds it now and has to settle or release it;
		// returning ctx's error instead would drop a claimed job on the floor.
		job, err := q.TryPop(ctx, "pop")
		if err == nil {
			return job, nil
		}
		if !errors.Is(err, ErrNoJob) {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// Peek returns the next job without claiming it.
func (q *SQLQueue) Peek() (*Job, error) {
	now := q.clock()
	row := q.db.QueryRow(q.rebind(
		`SELECT id, type, payload, attempts, max_attempts, batch_id, tenant `+nextJob), q.name, now)
	return q.scanClaim(row)
}
