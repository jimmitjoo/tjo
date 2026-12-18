package admin

import (
	"context"
	"database/sql"
	"fmt"
	"os"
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
