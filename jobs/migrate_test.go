package jobs

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

var schemaTables = []string{"tjo_jobs", "tjo_job_batches", "tjo_workflow_steps", "tjo_workflow_events"}

func dropSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range schemaTables {
		if _, err := db.Exec("DROP TABLE IF EXISTS " + table); err != nil {
			t.Fatal(err)
		}
	}
}

// migrateAll is what tjo.New runs on every start.
func migrateAll(db *sql.DB, dialect Dialect) error {
	q := NewSQLQueue(db, "default", dialect)
	if err := q.Migrate(context.Background()); err != nil {
		return err
	}
	if err := NewBatches(db, dialect, q).Migrate(context.Background()); err != nil {
		return err
	}
	return NewWorkflows(db, dialect).Migrate(context.Background())
}

func hasClaimIndex(t *testing.T, q *SQLQueue) bool {
	t.Helper()
	found, err := schemaHas(context.Background(), q.db, q.dialect, schemaObject{name: claimIndex, indexOn: "tjo_jobs"})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// Several instances starting at once on a new database must all start.
//
// CREATE TABLE IF NOT EXISTS is not atomic on Postgres: every instance finds
// no table, every instance creates it, and all but one fail with "relation
// already exists" or a duplicate key in pg_type. Four instances failed to
// start together thirty times out of thirty, and New returns that error.
func TestInstancesStartingTogetherOnANewDatabaseAllStart(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		t.Cleanup(func() { dropSchema(t, q.db) })

		for round := 0; round < 30; round++ {
			dropSchema(t, q.db)

			var wg sync.WaitGroup
			errs := make(chan error, 4)
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs <- migrateAll(q.db, q.dialect)
				}()
			}
			wg.Wait()
			close(errs)

			for err := range errs {
				if err != nil {
					t.Fatalf("round %d: an instance failed to start: %v", round, err)
				}
			}
			if !hasClaimIndex(t, q) {
				t.Fatalf("round %d: every instance started and the index is missing", round)
			}
		}
	})
}

// asRowsOnlyRole returns a connection to q's database as a role that may read
// and write the rows of the queue's tables and may not change the schema.
// Skips on SQLite, which has no roles.
func asRowsOnlyRole(t *testing.T, q *SQLQueue) *sql.DB {
	t.Helper()

	var (
		driver, dsn string
		setup       []string
	)
	switch q.dialect {
	case DialectPostgres:
		u, err := url.Parse(os.Getenv("TJO_TEST_POSTGRES_DSN"))
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword("tjo_rows_only", "rows")
		driver, dsn = "pgx", u.String()
		setup = []string{
			`DROP ROLE IF EXISTS tjo_rows_only`,
			`CREATE ROLE tjo_rows_only LOGIN PASSWORD 'rows'`,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON tjo_jobs, tjo_job_batches, tjo_workflow_steps, tjo_workflow_events TO tjo_rows_only`,
		}
		t.Cleanup(func() {
			q.db.Exec(`DROP OWNED BY tjo_rows_only`)
			q.db.Exec(`DROP ROLE IF EXISTS tjo_rows_only`)
		})
	case DialectMySQL:
		cfg, err := mysql.ParseDSN(os.Getenv("TJO_TEST_MYSQL_DSN"))
		if err != nil {
			t.Fatal(err)
		}
		setup = []string{
			`DROP USER IF EXISTS 'tjo_rows_only'@'%'`,
			`CREATE USER 'tjo_rows_only'@'%' IDENTIFIED BY 'rows'`,
			"GRANT SELECT, INSERT, UPDATE, DELETE ON `" + cfg.DBName + "`.* TO 'tjo_rows_only'@'%'",
		}
		cfg.User, cfg.Passwd = "tjo_rows_only", "rows"
		driver, dsn = "mysql", cfg.FormatDSN()
		t.Cleanup(func() { q.db.Exec(`DROP USER IF EXISTS 'tjo_rows_only'@'%'`) })
	default:
		t.Skip("SQLite has no roles")
	}

	for _, stmt := range setup {
		if _, err := q.db.Exec(stmt); err != nil {
			t.Skipf("the test connection may not create roles: %v", err)
		}
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("connecting as the rows-only role: %v", err)
	}
	return db
}

// An application whose database role may not change the schema must start,
// when the schema is already there.
//
// That is how a production database is usually set up: migrations run as one
// role, the application as another. Migrate sent CREATE TABLE IF NOT EXISTS
// regardless, and the database refuses the statement before it looks whether
// the table exists: "permission denied for schema public" on Postgres, on
// every boot, from New, with nothing an operator could do about it.
func TestStartsAsARoleThatMayNotChangeTheSchema(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		t.Cleanup(func() { dropSchema(t, q.db) })
		if err := migrateAll(q.db, q.dialect); err != nil {
			t.Fatal(err)
		}

		app := asRowsOnlyRole(t, q)

		// The premise: this role really cannot create a table.
		if _, err := app.Exec(`CREATE TABLE tjo_not_allowed (id INT)`); err == nil {
			app.Exec(`DROP TABLE tjo_not_allowed`)
			t.Fatal("the rows-only role can create tables, so this test would prove nothing")
		}

		if err := migrateAll(app, q.dialect); err != nil {
			t.Fatalf("an application without schema rights could not start on a complete schema: %v", err)
		}

		// And it can work.
		queue := NewSQLQueue(app, "default", q.dialect)
		if err := queue.Push(NewJob("work", "default", nil)); err != nil {
			t.Fatal(err)
		}
		job, err := queue.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if err := queue.Complete(ctx, job); err != nil {
			t.Fatal(err)
		}

		// With the index gone as well, it still starts: slower, said in the
		// log, and not down.
		drop := `DROP INDEX ` + claimIndex
		if q.dialect == DialectMySQL {
			drop += ` ON tjo_jobs`
		}
		if _, err := q.db.Exec(drop); err != nil {
			t.Fatal(err)
		}
		if err := migrateAll(app, q.dialect); err != nil {
			t.Errorf("a missing index kept an application without schema rights from starting: %v", err)
		}

		// A missing table is another matter, and the error says what to run.
		if _, err := q.db.Exec(`DROP TABLE tjo_workflow_events`); err != nil {
			t.Fatal(err)
		}
		if err := migrateAll(app, q.dialect); err == nil {
			t.Error("Migrate reported success with a table missing that it could not create")
		}
	})
}

// A table that exists without the claim index gets it.
//
// On MySQL the index was part of CREATE TABLE IF NOT EXISTS, which does
// nothing to a table that is already there. And every MySQL table made before
// that is one without the index: Migrate created the table and then failed on
// CREATE INDEX IF NOT EXISTS, which MySQL does not have. This starts from that
// table, as v0.14.0 left it.
func TestATableFromBeforeTheIndexGetsIt(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		if q.dialect == DialectMySQL {
			dropSchema(t, q.db)
			if _, err := q.db.Exec(`CREATE TABLE IF NOT EXISTS tjo_jobs (
				id           VARCHAR(191) PRIMARY KEY,
				queue        VARCHAR(191) NOT NULL,
				type         VARCHAR(191) NOT NULL,
				priority     INT NOT NULL DEFAULT 0,
				payload      TEXT NOT NULL,
				status       VARCHAR(32) NOT NULL,
				attempts     INT NOT NULL DEFAULT 0,
				max_attempts INT NOT NULL DEFAULT 3,
				scheduled_at DATETIME NULL,
				locked_at    DATETIME NULL,
				locked_by    VARCHAR(191) NULL,
				last_error   TEXT NULL,
				created_at   DATETIME NOT NULL,
				updated_at   DATETIME NOT NULL
			)`); err != nil {
				t.Fatal(err)
			}
		} else if _, err := q.db.Exec(`DROP INDEX ` + claimIndex); err != nil {
			t.Fatal(err)
		}
		if hasClaimIndex(t, q) {
			t.Fatal("the table has the index before Migrate, so this test would prove nothing")
		}

		// A job enqueued by the old version, waiting through the upgrade.
		waiting := NewJob("work", "default", nil)
		if err := q.Push(waiting); err != nil {
			t.Fatal(err)
		}

		if err := q.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if !hasClaimIndex(t, q) {
			t.Error("Migrate left an existing table without its index")
		}

		// The new version on the old table: whole seconds on MySQL, and the
		// queue works all the same.
		job, err := q.TryPop(ctx, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if job.ID != waiting.ID {
			t.Errorf("claimed %s, want the job that was waiting", job.ID)
		}
		if err := q.Extend(ctx, job); err != nil {
			t.Errorf("Extend: %v", err)
		}
		if err := q.Extend(ctx, job); err != nil {
			t.Errorf("a second Extend in the same second: %v", err)
		}
		if err := q.Complete(ctx, job); err != nil {
			t.Errorf("Complete: %v", err)
		}
	})
}

// Upgrading from v0.15/v0.16 adds tjo_jobs_claim_order alongside the old
// ascending tjo_jobs_claim index (kept so rolling-deploy old instances do not
// rebuild it), folds legacy waiting statuses ('retrying', 'scheduled') into
// 'pending' without losing retry counts or priority order, and still claims
// without sorting even while both indexes are present.
func TestUpgradingFromLegacyClaimIndexAndStatuses(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()

		drop := `DROP INDEX ` + claimIndex
		if q.dialect == DialectMySQL {
			drop += ` ON tjo_jobs`
		}
		if _, err := q.db.Exec(drop); err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(`CREATE INDEX ` + legacyClaimIndex + ` ON tjo_jobs (queue, status, priority, created_at)`); err != nil {
			t.Fatal(err)
		}

		now := time.Now().UTC()
		past := now.Add(-time.Minute)
		future := now.Add(time.Hour)

		insert := q.rebind(`INSERT INTO tjo_jobs
			(id, queue, type, priority, payload, status, attempts, max_attempts, scheduled_at, last_error, created_at, updated_at)
			VALUES (?, ?, 'work', ?, '{}', ?, ?, 3, ?, ?, ?, ?)`)

		for _, row := range []struct {
			id       string
			priority int
			status   string
			attempts int
			sched    any
			lastErr  any
		}{
			{"low-pending", 0, "pending", 0, nil, nil},
			{"med-scheduled", 1, "scheduled", 0, past, nil},
			{"high-retrying", 2, "retrying", 1, past, "transient"},
			{"future-retrying", 3, "retrying", 1, future, "wait"},
		} {
			if _, err := q.db.Exec(insert, row.id, q.name, row.priority, row.status, row.attempts, row.sched, row.lastErr, now, now); err != nil {
				t.Fatal(err)
			}
		}

		if err := q.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		if !hasClaimIndex(t, q) {
			t.Fatalf("Migrate did not create %s", claimIndex)
		}
		hasOld, err := schemaHas(ctx, q.db, q.dialect, schemaObject{name: legacyClaimIndex, indexOn: "tjo_jobs"})
		if err != nil {
			t.Fatal(err)
		}
		if !hasOld {
			t.Errorf("Migrate dropped %s; keeping it avoids rebuilds by older instances during a rolling deploy", legacyClaimIndex)
		}

		if got := q.CountByStatus(JobStatusRetrying); got != 2 {
			t.Errorf("CountByStatus(retrying) = %d, want 2", got)
		}
		if got := q.CountByStatus(JobStatusPending); got != 2 {
			t.Errorf("CountByStatus(pending) = %d, want 2", got)
		}
		if got := q.Size(); got != 4 {
			t.Errorf("Size() = %d, want 4", got)
		}

		for _, want := range []string{"high-retrying", "med-scheduled", "low-pending"} {
			got, err := q.TryPop(ctx, "w1")
			if err != nil {
				t.Fatalf("TryPop (want %s): %v", want, err)
			}
			if got.ID != want {
				t.Fatalf("claimed %s, want %s", got.ID, want)
			}
		}
		if got, err := q.TryPop(ctx, "w1"); err != ErrNoJob {
			t.Fatalf("future retrying row was claimed early: %v, %v", got, err)
		}
	})
}

// A rows-only role starting against an un-upgraded v0.15/v0.16 table must
// still start, leave the old index intact when it cannot create the new one,
// and claim rows left at legacy waiting statuses.
func TestRowsOnlyRoleOnUnupgradedTableStartsAndClaimsLegacyRows(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		ctx := context.Background()
		t.Cleanup(func() { dropSchema(t, q.db) })
		if err := migrateAll(q.db, q.dialect); err != nil {
			t.Fatal(err)
		}

		drop := `DROP INDEX ` + claimIndex
		if q.dialect == DialectMySQL {
			drop += ` ON tjo_jobs`
		}
		if _, err := q.db.Exec(drop); err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(`CREATE INDEX ` + legacyClaimIndex + ` ON tjo_jobs (queue, status, priority, created_at)`); err != nil {
			t.Fatal(err)
		}

		now := time.Now().UTC()
		if _, err := q.db.Exec(q.rebind(
			`INSERT INTO tjo_jobs (id, queue, type, priority, payload, status, attempts, max_attempts, scheduled_at, last_error, created_at, updated_at)
			 VALUES ('legacy-1', 'default', 'work', 1, '{}', 'retrying', 1, 3, ?, 'old', ?, ?)`),
			now.Add(-time.Minute), now, now); err != nil {
			t.Fatal(err)
		}

		app := asRowsOnlyRole(t, q)
		queue := NewSQLQueue(app, "default", q.dialect)
		if err := queue.Migrate(ctx); err != nil {
			t.Fatalf("rows-only Migrate on un-upgraded table failed: %v", err)
		}

		hasOld, err := schemaHas(ctx, q.db, q.dialect, schemaObject{name: legacyClaimIndex, indexOn: "tjo_jobs"})
		if err != nil {
			t.Fatal(err)
		}
		if !hasOld {
			t.Errorf("rows-only Migrate dropped %s without creating %s", legacyClaimIndex, claimIndex)
		}

		got, err := queue.TryPop(ctx, "w1")
		if err != nil {
			t.Fatalf("TryPop on legacy retrying row: %v", err)
		}
		if got.ID != "legacy-1" {
			t.Errorf("claimed %s, want legacy-1", got.ID)
		}
	})
}

// On a large table, a slow index build can exhaust setupSQLQueue's startup
// context before the legacy-status fold runs. Migrate must treat the fold as
// best effort so the app still starts, leaving sweep and the empty-claim
// fallback to fold legacy rows.
func TestMigrateSucceedsWhenStatusFoldFails(t *testing.T) {
	eachSQLQueue(t, func(t *testing.T, q *SQLQueue) {
		now := time.Now().UTC()
		if _, err := q.db.Exec(q.rebind(
			`INSERT INTO tjo_jobs (id, queue, type, priority, payload, status, attempts, max_attempts, scheduled_at, last_error, created_at, updated_at)
			 VALUES ('fold-fail-1', ?, 'work', 1, '{}', 'retrying', 1, 3, ?, 'old', ?, ?)`),
			q.name, now.Add(-time.Minute), now, now); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		q.beforeFold = cancel
		defer func() { q.beforeFold = nil }()

		if err := q.Migrate(ctx); err != nil {
			t.Fatalf("Migrate failed when legacy status fold failed: %v", err)
		}

		// The legacy row is still claimable on normal operation via sweep.
		got, err := q.TryPop(context.Background(), "w1")
		if err != nil {
			t.Fatalf("TryPop after skipped fold: %v", err)
		}
		if got.ID != "fold-fail-1" {
			t.Errorf("claimed %s, want fold-fail-1", got.ID)
		}
	})
}
