package auth

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// authDB is one of the databases the stores in this package run on.
type authDB struct {
	name    string
	dialect Dialect
	driver  string
	dsn     string
}

// eachAuthDatabase runs fn on SQLite and, when their DSNs are set, on
// PostgreSQL, MySQL and MariaDB. The stores' Migrate used to run on the
// first two only, which is how three of them came to fail on MySQL, which
// has no CREATE INDEX IF NOT EXISTS (#317).
func eachAuthDatabase(t *testing.T, fn func(t *testing.T, d authDB)) {
	t.Helper()
	for _, c := range []struct {
		name, env, driver string
		dialect           Dialect
	}{
		{"sqlite", "", "sqlite", DialectSQLite},
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", DialectPostgres},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", DialectMySQL},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql", DialectMySQL},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := authDB{name: c.name, dialect: c.dialect, driver: c.driver}
			if c.env != "" {
				if d.dsn = os.Getenv(c.env); d.dsn == "" {
					t.Skip(c.env + " is not set")
				}
			} else {
				d.dsn = filepath.Join(t.TempDir(), "auth.db")
			}
			fn(t, d)
		})
	}
}

// open returns a connection pool to the database, closed when t ends. On
// SQLite each call is a database file of its own, and maxOpen, when above
// zero, limits its pool: one writer is what SQLite wants and what the reset
// store's transaction in Consume relies on for exclusivity.
func (d authDB) open(t *testing.T, maxOpen int) *sql.DB {
	t.Helper()
	dsn := d.dsn
	if d.name == "sqlite" {
		dsn = filepath.Join(t.TempDir(), "store.db")
	}
	db, err := sql.Open(d.driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if d.name == "sqlite" && maxOpen > 0 {
		db.SetMaxOpenConns(maxOpen)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping %s: %v", d.name, err)
	}
	return db
}

// fresh drops tables now and again when t ends, so a store's test starts
// from nothing on a server database that outlives it. The drop is
// registered after open's Close, so it runs before it.
func fresh(t *testing.T, db *sql.DB, tables ...string) {
	t.Helper()
	drop := func() {
		for _, table := range tables {
			db.Exec("DROP TABLE IF EXISTS " + table)
		}
	}
	drop()
	t.Cleanup(drop)
}

// resetTokens is a migrated SQLResetStore on an empty table.
func (d authDB) resetTokens(t *testing.T) *SQLResetStore {
	t.Helper()
	db := d.open(t, 1)
	s := NewSQLResetStore(db, d.dialect)
	fresh(t, db, s.table)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// identities is a migrated SQLIdentityStore on an empty table. Its SQLite
// pool is not limited: LinkIdentity holds a transaction while the tests
// query outside it.
func (d authDB) identities(t *testing.T) *SQLIdentityStore {
	t.Helper()
	db := d.open(t, 0)
	s := NewSQLIdentityStore(db, d.dialect)
	fresh(t, db, s.table)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// passkeys is a migrated SQLPasskeyStore on an empty table.
func (d authDB) passkeys(t *testing.T) *SQLPasskeyStore {
	t.Helper()
	db := d.open(t, 1)
	s := NewSQLPasskeyStore(db, d.dialect)
	fresh(t, db, s.table)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// hasIndex asks the database's own catalogue, not the code under test,
// whether table has the index.
func (d authDB) hasIndex(t *testing.T, db *sql.DB, table, index string) bool {
	t.Helper()
	var query string
	switch d.name {
	case "postgres":
		query = `SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = $1 AND indexname = $2`
	case "mysql", "mariadb":
		query = `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`
	default:
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND name = ?`
	}
	var n int
	if err := db.QueryRow(query, table, index).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

type migrator interface {
	Migrate(context.Context) error
}

// authStores is every store with a Migrate, on db, with its table and the
// index Migrate makes.
func authStores(db *sql.DB, dialect Dialect, suffix string) []struct {
	name, table, index string
	store              migrator
} {
	reset := NewSQLResetStore(db, dialect).WithTable("t317_reset" + suffix)
	ident := NewSQLIdentityStore(db, dialect).WithTable("t317_ident" + suffix)
	pass := NewSQLPasskeyStore(db, dialect).WithTable("t317_passkey" + suffix)
	return []struct {
		name, table, index string
		store              migrator
	}{
		{"reset", reset.table, reset.table + "_user", reset},
		{"identity", ident.table, ident.table + "_account_provider", ident},
		{"passkey", pass.table, pass.table + "_account", pass},
	}
}

// Every store's Migrate runs on every database, twice, as two starts of an
// application do, and leaves its index behind. On MySQL the three failed on
// every start with Error 1064 at "IF NOT EXISTS", after the table had been
// created, so the failure looked like a broken start (#317).
func TestStoresMigrateOnEveryDatabase(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		ctx := context.Background()
		db := d.open(t, 0)
		for _, s := range authStores(db, d.dialect, "") {
			t.Run(s.name, func(t *testing.T) {
				fresh(t, db, s.table)
				if err := s.store.Migrate(ctx); err != nil {
					t.Fatalf("first Migrate: %v", err)
				}
				if err := s.store.Migrate(ctx); err != nil {
					t.Fatalf("second Migrate (must be idempotent): %v", err)
				}
				if !d.hasIndex(t, db, s.table, s.index) {
					t.Errorf("Migrate made no index %s", s.index)
				}
			})
		}
	})
}

// The identity store's unique (account_id, provider) index is what stops two
// Google accounts sharing one application account. On MySQL it was never
// made; the database has to refuse the second row, not just the store.
func TestIdentityStoreRefusesASecondIdentityPerProviderOnEveryDatabase(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		s := d.identities(t)
		insert := s.rebind(`INSERT INTO ` + s.table + ` (provider, subject, account_id, created_at) VALUES (?, ?, ?, CURRENT_TIMESTAMP)`)
		if _, err := s.db.Exec(insert, "google", "g-1", "acct-1"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(insert, "google", "g-2", "acct-1"); err == nil {
			t.Fatal("a second google identity was stored for one account: the unique index is missing")
		}
	})
}

// Several instances of an application start at once and all migrate. The
// loser of a race to create a table or an index must see the winner's and
// carry on, not fail its start: a duplicate index is success.
func TestStoresMigrateConcurrently(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		ctx := context.Background()
		const starts = 4
		dbs := make([]*sql.DB, starts)
		for i := range dbs {
			if d.name == "sqlite" {
				// One file shared by every start, each with its own pool, and
				// a busy timeout as an application on SQLite has.
				if i == 0 {
					d.dsn = filepath.Join(t.TempDir(), "concurrent.db") + "?_pragma=busy_timeout(5000)"
				}
				db, err := sql.Open("sqlite", d.dsn)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				dbs[i] = db
				continue
			}
			dbs[i] = d.open(t, 0)
		}
		for round := 0; round < 3; round++ {
			suffix := fmt.Sprintf("_c%d", round)
			for _, s := range authStores(dbs[0], d.dialect, suffix) {
				fresh(t, dbs[0], s.table)
			}

			var (
				wg   sync.WaitGroup
				mu   sync.Mutex
				errs []string
			)
			start := make(chan struct{})
			for i := 0; i < starts; i++ {
				for _, s := range authStores(dbs[i], d.dialect, suffix) {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						if err := s.store.Migrate(ctx); err != nil {
							mu.Lock()
							errs = append(errs, fmt.Sprintf("%s store, start %d: %v", s.name, i, err))
							mu.Unlock()
						}
					}()
				}
			}
			close(start)
			wg.Wait()
			if len(errs) > 0 {
				t.Fatalf("round %d: %d concurrent Migrates failed:\n%s", round, len(errs), strings.Join(errs, "\n"))
			}
			for _, s := range authStores(dbs[0], d.dialect, suffix) {
				if !d.hasIndex(t, dbs[0], s.table, s.index) {
					t.Errorf("round %d: no index %s after the concurrent Migrates", round, s.index)
				}
			}
		}
	})
}
