package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/testdb"
)

// A key is the bytes it was given, on every database, whatever its length
// (#354). On MySQL and MariaDB tjo_cache.cache_key and
// tjo_cache_locks.lock_key were VARCHAR(191) in the server's default
// collation, which ignores case and accents, and a key longer than the column
// could not be stored at all.

func TestSQLCacheKeysDifferingInCaseAreDistinct(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		if err := c.Set(ctx, "user:Alice", "upper"); err != nil {
			t.Fatal(err)
		}
		// A key that was never written is a miss, not a hit with a nil value.
		if v, err := c.Get(ctx, "user:alice"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get(user:alice) after only Set(user:Alice) = (%#v, %v), want ErrNotFound", v, err)
		}

		if err := c.Set(ctx, "user:alice", "lower"); err != nil {
			t.Fatal(err)
		}
		got, err := GetTyped[string](ctx, c, "user:Alice")
		if err != nil || got != "upper" {
			t.Errorf("Get(user:Alice) = (%q, %v), want (upper, nil): the write to user:alice overwrote it", got, err)
		}
	})
}

// utf8mb4_bin, which the MySQL key columns were before #444, ignores
// trailing spaces: "k" and "k " were one key, one lock and one counter.
func TestSQLCacheKeysDifferingInATrailingSpaceAreDistinct(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		if err := c.Set(ctx, "k", "bare"); err != nil {
			t.Fatal(err)
		}
		if v, err := c.Get(ctx, "k "); !errors.Is(err, ErrNotFound) {
			t.Errorf(`Get("k ") after only Set("k") = (%#v, %v), want ErrNotFound`, v, err)
		}
		if err := c.Set(ctx, "k ", "spaced"); err != nil {
			t.Fatal(err)
		}
		if got, err := GetTyped[string](ctx, c, "k"); err != nil || got != "bare" {
			t.Errorf(`Get("k") = (%q, %v), want bare`, got, err)
		}
		a, err := c.Lock(ctx, "lock", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Release(ctx)
		b, err := c.Lock(ctx, "lock ", time.Minute)
		if err != nil {
			t.Fatalf(`Lock("lock ") while Lock("lock") is held: %v`, err)
		}
		defer b.Release(ctx)
		if n, err := c.Incr(ctx, "n", time.Minute); err != nil || n != 1 {
			t.Fatalf("Incr(n): %d, %v", n, err)
		}
		if n, err := c.Incr(ctx, "n ", time.Minute); err != nil || n != 1 {
			t.Errorf(`Incr("n ") after Incr("n") = %d, %v, want 1`, n, err)
		}
	})
}

func TestSQLCacheLocksOnKeysDifferingInCaseAreIndependent(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		a, err := c.Lock(ctx, "tjo:sched:overlap:Report", time.Minute)
		if err != nil {
			t.Fatalf("Lock(Report): %v", err)
		}
		defer a.Release(ctx)

		b, err := c.Lock(ctx, "tjo:sched:overlap:report", time.Minute)
		if err != nil {
			t.Fatalf("Lock(report) while Lock(Report) is held: %v; two keys share one lock", err)
		}
		defer b.Release(ctx)
	})
}

// longLockKey is a scheduler slot key whose task name alone fills the MySQL
// column, ending in the tick's Unix second.
func longLockKey(slot string) string {
	return "tjo:sched:slot:" + strings.Repeat("nightly-export-", 13) + ":" + slot
}

func TestSQLCacheLongLockKeyCanBeExtendedAndReleased(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		key := longLockKey("1797000000")
		lk, err := c.Lock(ctx, key, time.Minute)
		if err != nil {
			t.Fatalf("Lock(%d-character key): %v", len(c.Prefix+key), err)
		}
		if err := lk.Extend(ctx, time.Minute); err != nil {
			t.Errorf("Extend on a lock just taken: %v", err)
		}
		if err := lk.Release(ctx); err != nil {
			t.Errorf("Release on a lock just taken: %v", err)
		}
		again, err := c.Lock(ctx, key, time.Minute)
		if err != nil {
			t.Fatalf("Lock after Release: %v; the lock was never released", err)
		}
		_ = again.Release(ctx)
	})
}

func TestSQLCacheLongLockKeysSharingAPrefixAreIndependent(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		a, err := c.Lock(ctx, longLockKey("1797000000"), time.Minute)
		if err != nil {
			t.Fatalf("Lock(first tick): %v", err)
		}
		defer a.Release(ctx)
		b, err := c.Lock(ctx, longLockKey("1797000060"), time.Minute)
		if err != nil {
			t.Fatalf("Lock(next tick) while the first is held: %v; the two keys are one lock", err)
		}
		defer b.Release(ctx)
	})
}

func TestSQLCacheLongKeyCanBeSetAndGot(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		key := "report:" + strings.Repeat("x", 200)
		if err := c.Set(ctx, key, "v"); err != nil {
			t.Fatalf("Set(%d-character key): %v", len(key), err)
		}
		if has, err := c.Has(ctx, key); err != nil || !has {
			t.Errorf("Has = (%v, %v), want (true, nil)", has, err)
		}
		got, err := GetTyped[string](ctx, c, key)
		if err != nil || got != "v" {
			t.Fatalf("Get = (%q, %v), want (v, nil)", got, err)
		}
		if err := c.Forget(ctx, key); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Get(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get after Forget: %v, want ErrNotFound", err)
		}
	})
}

// A long key is stored under "sha256:" and a hash of it. A short key that
// spells that out is another key, as a cache entry and as a lock, whichever
// is written first: anyone who knows a long key can compute its hash.
func TestSQLCacheAKeySpellingAHashIsNotTheHashedKey(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		for i, order := range []string{"long first", "short first"} {
			long := fmt.Sprintf("report-%d:%s", i, strings.Repeat("x", 200))
			sum := sha256.Sum256([]byte(c.Prefix + long))
			short := "sha256:" + hex.EncodeToString(sum[:])
			keys := []string{long, short}
			if i == 1 {
				keys = []string{short, long}
			}

			for _, k := range keys {
				if err := c.Set(ctx, k, k); err != nil {
					t.Fatalf("%s: Set(%d-character key): %v", order, len(k), err)
				}
			}
			for _, k := range keys {
				if got, err := GetTyped[string](ctx, c, k); err != nil || got != k {
					t.Errorf("%s: Get(%.24s...) = (%.24q, %v), want its own value", order, k, got, err)
				}
			}

			first, err := c.Lock(ctx, keys[0], time.Minute)
			if err != nil {
				t.Fatalf("%s: Lock(%.24s...): %v", order, keys[0], err)
			}
			second, err := c.Lock(ctx, keys[1], time.Minute)
			if err != nil {
				t.Errorf("%s: Lock(%.24s...) while the other is held: %v; the two keys are one lock", order, keys[1], err)
			} else {
				_ = second.Release(ctx)
			}
			_ = first.Release(ctx)
		}
	})
}

// A long key is stored under a hash of it, so its row does not show its name.
// An invalidation that matched the row's key would miss it, and serve the
// stale value it was meant to remove.
func TestSQLCacheEmptyByMatchFindsALongKeyByItsName(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		gone := "report:" + strings.Repeat("x", 200)
		kept := "invoice:" + strings.Repeat("x", 200)
		for _, k := range []string{gone, kept} {
			if err := c.Set(ctx, k, "v"); err != nil {
				t.Fatalf("Set(%d-character key): %v", len(k), err)
			}
		}
		if err := c.EmptyByMatch(ctx, "report:*"); err != nil {
			t.Fatal(err)
		}
		if has, err := c.Has(ctx, gone); err != nil || has {
			t.Errorf("Has(report:...) after EmptyByMatch(report:*) = (%v, %v), want (false, nil)", has, err)
		}
		if has, err := c.Has(ctx, kept); err != nil || !has {
			t.Errorf("Has(invoice:...) after EmptyByMatch(report:*) = (%v, %v), want (true, nil)", has, err)
		}
	})
}

// Get tells a miss by the row holding no value under our key, so a nil value
// that was stored must still be a hit.
func TestSQLCacheStoredNilIsAHit(t *testing.T) {
	eachSQLCache(t, func(t *testing.T, c *SQLCache) {
		ctx := context.Background()
		if err := c.Set(ctx, "nothing", nil); err != nil {
			t.Fatal(err)
		}
		if v, err := c.Get(ctx, "nothing"); err != nil || v != nil {
			t.Errorf("Get of a stored nil = (%#v, %v), want (nil, nil)", v, err)
		}
	})
}

// oldTables is what Migrate created on MySQL and MariaDB before #354, with
// keys in the server's default collation, and before #444 (v0.23), with
// keys in utf8mb4_bin, which ignores trailing spaces.
func oldTables(keys string) []string {
	return []string{
		`DROP TABLE IF EXISTS tjo_cache, tjo_cache_locks, tjo_cache_counters`,
		`CREATE TABLE tjo_cache (
		cache_key  VARCHAR(191) ` + keys + ` PRIMARY KEY,
		value      LONGBLOB NOT NULL,
		expires_at DATETIME(6) NULL
	)`,
		`CREATE INDEX tjo_cache_expires ON tjo_cache (expires_at)`,
		`CREATE TABLE tjo_cache_locks (
		lock_key   VARCHAR(191) ` + keys + ` PRIMARY KEY,
		owner      VARCHAR(191) ` + keys + ` NOT NULL,
		expires_at DATETIME(6) NOT NULL
	)`,
		`CREATE INDEX tjo_cache_locks_expires ON tjo_cache_locks (expires_at)`,
		`CREATE TABLE tjo_cache_counters (
		counter_key VARCHAR(191) ` + keys + ` PRIMARY KEY,
		n           BIGINT NOT NULL,
		expires_at  BIGINT NOT NULL
	)`,
		`CREATE INDEX tjo_cache_counters_expires ON tjo_cache_counters (expires_at)`,
	}
}

// olds are the key collations of oldTables: before #354 and before #444.
var olds = []struct{ name, keys string }{
	{"default collation", ""},
	{"utf8mb4_bin", "CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"},
}

// keyColumns are the columns #354 makes binary, written out here rather than
// read from the code under test.
var keyColumns = []string{"tjo_cache.cache_key", "tjo_cache_counters.counter_key", "tjo_cache_locks.lock_key", "tjo_cache_locks.owner"}

// eachMySQLServer runs fn on MySQL and MariaDB, in a database of its own
// with no tables in it, and gives it that database's DSN.
func eachMySQLServer(t *testing.T, fn func(t *testing.T, db *sql.DB, dsn string)) {
	t.Helper()
	for _, srv := range []struct{ name, env string }{
		{"mysql", "TJO_TEST_MYSQL_DSN"},
		{"mariadb", "TJO_TEST_MARIADB_DSN"},
	} {
		t.Run(srv.name, func(t *testing.T) {
			dsn := os.Getenv(srv.env)
			if dsn == "" {
				t.Skip(srv.env + " is not set")
			}
			dsn = testdb.MySQL(t, dsn)
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			fn(t, db, dsn)
		})
	}
}

func makeOldTables(t *testing.T, db *sql.DB, keys string) {
	t.Helper()
	for _, stmt := range oldTables(keys) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for column, collation := range keyCollations(t, db) {
		if sqlkeys.Exact(collation) {
			t.Fatalf("setting up an old table: %s is %s already", column, collation)
		}
	}
}

// keyCollations returns the collation of every key column, by table.column.
func keyCollations(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT CONCAT(table_name, '.', column_name), COALESCE(collation_name, '')
		FROM information_schema.columns
		WHERE table_schema = DATABASE() AND table_name IN ('tjo_cache', 'tjo_cache_locks', 'tjo_cache_counters')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	all := map[string]string{}
	for rows.Next() {
		var column, collation string
		if err := rows.Scan(&column, &collation); err != nil {
			t.Fatal(err)
		}
		all[strings.ToLower(column)] = collation
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range keyColumns {
		got[c] = all[c]
	}
	return got
}

func assertBinaryKeys(t *testing.T, db *sql.DB, when string) {
	t.Helper()
	for column, collation := range keyCollations(t, db) {
		if !sqlkeys.Exact(collation) {
			t.Errorf("%s: %s has collation %q, want an exact one", when, column, collation)
		}
	}
}

// migrateSaying runs Migrate and returns what it logged, and the DDL it
// advised by table.
func migrateSaying(t *testing.T, c *SQLCache) (logged string, advised map[string]string, err error) {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	err = c.Migrate(context.Background())
	slog.SetDefault(old)

	advised = map[string]string{}
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		var rec struct{ Msg, Table, DDL string }
		if json.Unmarshal(line, &rec) == nil && strings.Contains(rec.Msg, "key columns") {
			advised[rec.Table] = rec.DDL
		}
	}
	return buf.String(), advised, err
}

// asRowsOnlyRole returns a connection to dsn's database as a user that may
// read and write rows and may not change the schema.
func asRowsOnlyRole(t *testing.T, db *sql.DB, dsn string) *sql.DB {
	t.Helper()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Users belong to the server, so the name is the run's own (#255).
	user := testdb.Name("tjo_rows")
	for _, stmt := range []string{
		`CREATE USER '` + user + `'@'%' IDENTIFIED BY 'rows'`,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON `" + cfg.DBName + "`.* TO '" + user + "'@'%'",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Skipf("the test connection may not create users: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP USER IF EXISTS '` + user + `'@'%'`) })
	cfg.User, cfg.Passwd = user, "rows"
	rows, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rows.Close() })
	return rows
}

// Converting an old table changes a column's collation, which rebuilds the
// table with ALGORITHM=COPY and blocks writes to it until the copy is done,
// and tjo_cache can be large. So Migrate never runs it at start: it says, on
// every start, which statement to run, and starts as before, as a role that
// may not change the schema too. The statement converts the table and keeps
// its rows.
func TestSQLCacheMigrateLeavesOldKeyColumnsAndSaysWhatToRun(t *testing.T) {
	eachMySQLServer(t, func(t *testing.T, db *sql.DB, dsn string) {
		ctx := context.Background()
		c := NewSQLCache(db, DialectMySQL, "old:")
		if logged, _, err := migrateSaying(t, c); err != nil || logged != "" {
			t.Fatalf("Migrate on a new database: err=%v, logged %s", err, logged)
		}
		assertBinaryKeys(t, db, "new tables")

		rows := asRowsOnlyRole(t, db, dsn)
		for _, old := range olds {
			t.Run(old.name, func(t *testing.T) {
				makeOldTables(t, db, old.keys)
				if err := c.Set(ctx, "kept", "v"); err != nil {
					t.Fatal(err)
				}
				_, advised, err := migrateSaying(t, c)
				if err != nil {
					t.Fatalf("Migrate on old tables: %v", err)
				}
				for column, collation := range keyCollations(t, db) {
					if sqlkeys.Exact(collation) {
						t.Errorf("Migrate converted %s at start", column)
					}
				}
				if err := NewSQLCache(rows, DialectMySQL, "old:").Migrate(ctx); err != nil {
					t.Errorf("Migrate as a rows-only role on old tables: %v", err)
				}

				for _, table := range []string{"tjo_cache", "tjo_cache_counters", "tjo_cache_locks"} {
					ddl := advised[table]
					if !strings.HasPrefix(ddl, "ALTER TABLE "+table+" ") {
						t.Fatalf("Migrate advised %q for %s", ddl, table)
					}
					if _, err := db.Exec(ddl); err != nil {
						t.Fatalf("running the advised %q: %v", ddl, err)
					}
				}
				assertBinaryKeys(t, db, "after the advised statements")
				if got, err := GetTyped[string](ctx, c, "kept"); err != nil || got != "v" {
					t.Errorf("after the advised statements Get(kept) = (%q, %v), want (v, nil)", got, err)
				}
				if logged, _, err := migrateSaying(t, c); err != nil || logged != "" {
					t.Errorf("Migrate on converted tables: err=%v, logged %s", err, logged)
				}
				// And the next start, as a role with rights to the rows
				// only, runs no DDL and says nothing.
				if logged, _, err := migrateSaying(t, NewSQLCache(rows, DialectMySQL, "old:")); err != nil || logged != "" {
					t.Errorf("Migrate on converted tables, rows only: err=%v, logged %s", err, logged)
				}
			})
		}
	})
}

// A role that may only read and write rows, on a schema made before the
// counters table, starts: there is no counters table to check the keys of.
func TestSQLCacheMigrateWithoutTheCountersTableAsARowsOnlyRole(t *testing.T) {
	eachMySQLServer(t, func(t *testing.T, db *sql.DB, dsn string) {
		c := NewSQLCache(db, DialectMySQL, "old:")
		if err := c.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DROP TABLE tjo_cache_counters`); err != nil {
			t.Fatal(err)
		}
		if err := NewSQLCache(asRowsOnlyRole(t, db, dsn), DialectMySQL, "old:").Migrate(context.Background()); err != nil {
			t.Errorf("Migrate as a rows-only role without tjo_cache_counters: %v", err)
		}
	})
}

// Until the advised statement is run, an old table still takes user:alice
// for user:Alice. Get and Has then find the row of the other spelling, which
// holds no value under their key: a miss, never the other key's value.
func TestSQLCacheOnAnOldTableAnotherSpellingIsAMiss(t *testing.T) {
	eachMySQLServer(t, func(t *testing.T, db *sql.DB, _ string) {
		ctx := context.Background()
		makeOldTables(t, db, "")
		c := NewSQLCache(db, DialectMySQL, "old:")
		if err := c.Set(ctx, "user:Alice", "upper"); err != nil {
			t.Fatal(err)
		}
		if v, err := c.Get(ctx, "user:alice"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get(user:alice) on an old table = (%#v, %v), want ErrNotFound", v, err)
		}
		if has, err := c.Has(ctx, "user:alice"); err != nil || has {
			t.Errorf("Has(user:alice) on an old table = (%v, %v), want (false, nil)", has, err)
		}
	})
}
