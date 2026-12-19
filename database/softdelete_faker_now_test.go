package database

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/internal/testdb"
	_ "modernc.org/sqlite"
)

func eachTimestampDB(t *testing.T, fn func(t *testing.T, name string, db *sql.DB, dialect Dialect, timeCol string)) {
	t.Helper()
	cases := []struct {
		name, env, driver, timeCol string
	}{
		{"sqlite", "", "sqlite", "DATETIME"},
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", "TIMESTAMPTZ"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", "DATETIME(6)"},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql", "DATETIME(6)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var db *sql.DB
			if c.env == "" {
				var err error
				if db, err = sql.Open(c.driver, filepath.Join(t.TempDir(), "ts.db")); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
			} else {
				dsn := os.Getenv(c.env)
				if dsn == "" {
					t.Skip(c.env + " is not set")
				}
				db = testdb.Open(t, c.driver, dsn)
			}
			fn(t, c.name, db, DialectFor(c.name), c.timeCol)
		})
	}
}

// Regression (#370): SoftDelete must bind a real UTC time.Time rather than the
// literal string "NOW()", so it succeeds on MySQL/MariaDB and scans back as a
// time.Time on SQLite and PostgreSQL.
func TestSoftDeleteStoresATimestampOnEveryDatabase(t *testing.T) {
	eachTimestampDB(t, func(t *testing.T, name string, db *sql.DB, dialect Dialect, timeCol string) {
		ctx := context.Background()
		if _, err := db.Exec(`CREATE TABLE tjo_soft_del (id INT PRIMARY KEY, name VARCHAR(50) NOT NULL, deleted_at ` + timeCol + ` NULL)`); err != nil {
			t.Fatal(err)
		}
		if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_soft_del").Insert(ctx, map[string]any{
			"id":   1,
			"name": "alice",
		}); err != nil {
			t.Fatal(err)
		}

		before := time.Now().UTC().Add(-time.Minute)
		if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_soft_del").Where("id", "=", 1).SoftDelete(ctx); err != nil {
			t.Fatalf("SoftDelete on %s: %v", name, err)
		}
		after := time.Now().UTC().Add(time.Minute)

		var at sql.NullTime
		if err := db.QueryRowContext(ctx, `SELECT deleted_at FROM tjo_soft_del WHERE id = 1`).Scan(&at); err != nil {
			var raw any
			_ = db.QueryRowContext(ctx, `SELECT deleted_at FROM tjo_soft_del WHERE id = 1`).Scan(&raw)
			t.Fatalf("scan deleted_at on %s (raw %T %v): %v", name, raw, raw, err)
		}
		if !at.Valid || at.Time.Before(before) || at.Time.After(after) {
			t.Fatalf("deleted_at on %s = %+v, want within 1 minute of now", name, at)
		}
	})
}

// Regression (#370): Faker.Now must return a real UTC time.Time rather than the
// literal string "NOW()", so seeded timestamp columns work on MySQL/MariaDB and
// scan back as time.Time on SQLite and PostgreSQL.
func TestFakerNowStoresATimestampOnEveryDatabase(t *testing.T) {
	eachTimestampDB(t, func(t *testing.T, name string, db *sql.DB, dialect Dialect, timeCol string) {
		ctx := context.Background()
		if _, err := db.Exec(`CREATE TABLE tjo_seed_ts (id INT PRIMARY KEY, name VARCHAR(50) NOT NULL, created_at ` + timeCol + ` NULL)`); err != nil {
			t.Fatal(err)
		}

		faker := NewFaker()
		before := time.Now().UTC().Add(-time.Minute)

		if _, err := NewQueryBuilder(db).WithDialect(dialect).Table("tjo_seed_ts").Insert(ctx, map[string]any{
			"id":         1,
			"name":       "via-qb",
			"created_at": faker.Now(),
		}); err != nil {
			t.Fatalf("QueryBuilder.Insert with Faker.Now on %s: %v", name, err)
		}

		// Factory.Insert / BaseSeeder.BulkInsert uses ? placeholders (Postgres
		// placeholder rebind is tracked separately), so run it on ? dialects.
		if dialect == DialectQuestion {
			err := NewFactory().Create(2, map[string]any{
				"id":         func(i int) any { return i + 2 },
				"name":       faker.Name(),
				"created_at": faker.Now(),
			}).Insert(db, "tjo_seed_ts")
			if err != nil {
				t.Fatalf("Factory.Insert with Faker.Now on %s: %v", name, err)
			}
		}

		after := time.Now().UTC().Add(time.Minute)

		rows, err := db.QueryContext(ctx, `SELECT id, created_at FROM tjo_seed_ts ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()

		count := 0
		for rows.Next() {
			var id int
			var at sql.NullTime
			if err := rows.Scan(&id, &at); err != nil {
				t.Fatalf("scan created_at on %s: %v", name, err)
			}
			if !at.Valid || at.Time.Before(before) || at.Time.After(after) {
				t.Fatalf("row %d created_at on %s = %+v, want within 1 minute of now", id, name, at)
			}
			count++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		wantRows := 1
		if dialect == DialectQuestion {
			wantRows = 3
		}
		if count != wantRows {
			t.Fatalf("got %d rows on %s, want %d", count, name, wantRows)
		}
	})
}
