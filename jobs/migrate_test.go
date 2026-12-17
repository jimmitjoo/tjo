package jobs

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"sync"
	"testing"

	"github.com/go-sql-driver/mysql"
)

var schemaTables = []string{"tjo_jobs", "tjo_workflow_steps", "tjo_workflow_events"}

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
	if err := NewSQLQueue(db, "default", dialect).Migrate(context.Background()); err != nil {
		return err
	}
	return NewWorkflows(db, dialect).Migrate(context.Background())
}

func hasClaimIndex(t *testing.T, q *SQLQueue) bool {
	t.Helper()
	found, err := schemaHas(context.Background(), q.db, q.dialect, schemaObject{name: "tjo_jobs_claim", indexOn: "tjo_jobs"})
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
			`GRANT SELECT, INSERT, UPDATE, DELETE ON tjo_jobs, tjo_workflow_steps, tjo_workflow_events TO tjo_rows_only`,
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
		drop := `DROP INDEX tjo_jobs_claim`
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
		} else if _, err := q.db.Exec(`DROP INDEX tjo_jobs_claim`); err != nil {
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
