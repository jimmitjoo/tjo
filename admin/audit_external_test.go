package admin

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// Audit.Migrate on the servers applications run in production. MySQL has
// no CREATE INDEX IF NOT EXISTS (MariaDB and PostgreSQL do), so on MySQL
// Migrate created the table and then failed on the index, every time: an
// application that migrated its panel's audit trail at start could not start
// on MySQL at all. Run twice, because the second run meets the index the
// first one made.
func TestAuditMigratesOnExternalDatabases(t *testing.T) {
	cases := []struct{ name, env, sqlDriver, driver string }{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", "postgres"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", "mysql"},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql", "mariadb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.env))
			if dsn == "" {
				t.Skipf("%s not set", tc.env)
			}
			db, err := sql.Open(tc.sqlDriver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			table := fmt.Sprintf("tjo_admin_audit_t%d", time.Now().UnixNano()%1_000_000_000)
			t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
			audit := NewAudit(db, tc.driver).WithTable(table)

			ctx := context.Background()
			// Several instances starting at once all migrate: on MySQL each
			// can find the index missing and try to create it.
			errs := make(chan error, 4)
			for range 4 {
				go func() { errs <- audit.Migrate(ctx) }()
			}
			for range 4 {
				if err := <-errs; err != nil {
					t.Fatalf("concurrent Migrate: %v", err)
				}
			}
			for run := 1; run <= 2; run++ {
				if err := audit.Migrate(ctx); err != nil {
					t.Fatalf("Migrate run %d: %v", run, err)
				}
			}
			if err := audit.Record(ctx, Entry{At: time.Now().UTC(), Actor: "user:1", Action: ActionUpdate, Resource: "products", RecordID: "7", Changes: map[string]any{"name": []any{"a", "b"}}}); err != nil {
				t.Fatal(err)
			}
			entries, err := audit.For(ctx, "products", "7", 10)
			if err != nil || len(entries) != 1 {
				t.Fatalf("For = %v, %v; want the one entry", entries, err)
			}
		})
	}
}

// Many instances starting at once. On MySQL a CREATE TABLE or CREATE INDEX
// that loses a race with another instance's DDL can fail with a deadlock
// (1213) or a metadata-lock timeout before that other DDL is visible, so a
// single look-again is not enough: Migrate must look and try again.
func TestAuditMigrateSurvivesManyConcurrentStarts(t *testing.T) {
	cases := []struct{ name, env, sqlDriver, driver string }{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", "postgres"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", "mysql"},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql", "mariadb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.env))
			if dsn == "" {
				t.Skipf("%s not set", tc.env)
			}
			db, err := sql.Open(tc.sqlDriver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			db.SetMaxOpenConns(32)

			const rounds, starts = 3, 16
			for round := range rounds {
				table := fmt.Sprintf("tjo_admin_audit_s%d_%d", time.Now().UnixNano()%1_000_000_000, round)
				t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
				audit := NewAudit(db, tc.driver).WithTable(table)

				start := make(chan struct{})
				errs := make(chan error, starts)
				for range starts {
					go func() { <-start; errs <- audit.Migrate(context.Background()) }()
				}
				close(start)
				for range starts {
					if err := <-errs; err != nil {
						t.Fatalf("round %d: concurrent Migrate: %v", round, err)
					}
				}
			}
		})
	}
}

// A create that fails for a passing reason (another instance holding a lock
// on the schema) and finds nothing when it looks again must try again, not
// stop the application. Here another connection holds the SQLite database
// for a moment, the way a concurrent DDL holds MySQL's metadata lock.
func TestAuditMigrateTriesAgainWhenTheSchemaIsBrieflyLocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(4)

	holder, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	ctx := context.Background()
	conn, err := holder.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(150 * time.Millisecond)
		_, _ = conn.ExecContext(ctx, "COMMIT")
		_ = conn.Close()
		close(released)
	}()
	// Registered after holder.Close, so it runs first: the holder's
	// connection is released before the database is closed, even when the
	// test fails.
	t.Cleanup(func() { <-released })

	if err := NewAudit(db, "sqlite").Migrate(ctx); err != nil {
		t.Fatalf("Migrate while the schema was briefly locked: %v", err)
	}
}
