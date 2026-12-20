// Package testdb gives each test a database of its own, with a random name,
// on the shared servers the TJO_TEST_*_DSN variables name: CREATE DATABASE
// tjo_test_<random> on PostgreSQL, MySQL and MariaDB alike, dropped when the
// test ends, and on SQLite a file in t.TempDir(). ForEach runs a test on each
// of them.
//
// The packages used to create and drop fixed names on those servers:
// tjo_jobs in the default database, a schema called tjo_payments_test, a role
// called tjo_rows_only. Two runs at once (two developers, two agent sessions,
// overlapping CI jobs on one server) then dropped each other's tables mid-test
// and failed with "Table 'tjo_payments_test.tjo_jobs' doesn't exist" (#255).
//
// A database and not a schema on PostgreSQL too: a NOTIFY reaches every
// listener in the database, whatever its search_path, so a schema of its own
// still let one run hear another's messages.
package testdb

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Kind is the SQL a database speaks. MariaDB is KindMySQL: to the code under
// test it is MySQL. A package maps it to its own Dialect; testdb cannot name
// those, since the packages' own tests import it.
type Kind int

const (
	KindSQLite Kind = iota
	KindPostgres
	KindMySQL
)

// Engine is one database a test runs on.
type Engine struct {
	Name      string // the subtest's name: "sqlite", "postgres", "mysql-foundrows", ...
	Kind      Kind
	Driver    string // for sql.Open: "sqlite", "pgx" or "mysql"
	FoundRows bool   // clientFoundRows=true: MySQL counts matched rows, not changed ones
	dsn       string // the server's; Open and DSN isolate it
}

// engines is every engine ForEach runs, with the variable naming its server.
// MySQL and MariaDB each run twice, with and without clientFoundRows, the
// setting behind #225 and #439: a decision taken from a row count holds in
// one mode and not in the other.
var engines = []struct {
	Engine
	env string
}{
	{Engine{Name: "sqlite", Kind: KindSQLite, Driver: "sqlite"}, ""},
	{Engine{Name: "postgres", Kind: KindPostgres, Driver: "pgx"}, "TJO_TEST_POSTGRES_DSN"},
	{Engine{Name: "mysql", Kind: KindMySQL, Driver: "mysql"}, "TJO_TEST_MYSQL_DSN"},
	{Engine{Name: "mysql-foundrows", Kind: KindMySQL, Driver: "mysql", FoundRows: true}, "TJO_TEST_MYSQL_DSN"},
	{Engine{Name: "mariadb", Kind: KindMySQL, Driver: "mysql"}, "TJO_TEST_MARIADB_DSN"},
	{Engine{Name: "mariadb-foundrows", Kind: KindMySQL, Driver: "mysql", FoundRows: true}, "TJO_TEST_MARIADB_DSN"},
}

// ForEach runs fn as a subtest on each engine: SQLite always, and each server
// only when its TJO_TEST_*_DSN is set.
func ForEach(t *testing.T, fn func(t *testing.T, e Engine)) {
	t.Helper()
	for _, c := range engines {
		t.Run(c.Name, func(t *testing.T) {
			e := c.Engine
			if c.env != "" {
				if e.dsn = os.Getenv(c.env); e.dsn == "" {
					t.Skip(c.env + " is not set")
				}
			}
			if e.Kind == KindMySQL {
				e.dsn = withFoundRows(t, e.dsn, e.FoundRows)
			}
			fn(t, e)
		})
	}
}

// Open is a database of the test's own on e, closed and dropped when t ends.
// Every call is a new database: a test that needs a handle and its DSN calls
// DSN once and opens that, never both Open and DSN.
func (e Engine) Open(t testing.TB) *sql.DB {
	t.Helper()
	db := Open(t, e.Driver, e.dsn)
	if err := db.Ping(); err != nil {
		t.Fatalf("testdb: ping %s: %v", e.Name, err)
	}
	return db
}

// DSN is a new database of the test's own on e, as Open makes it, for a test
// that opens it more than once. It is dropped when t ends; a handle opened on
// it must be closed before then, so register its Close after calling DSN.
func (e Engine) DSN(t testing.TB) string {
	t.Helper()
	return Isolate(t, e.Driver, e.dsn)
}

// withFoundRows sets clientFoundRows in a MySQL DSN to on, whatever the
// variable said, so that each engine is the mode its name says.
func withFoundRows(t testing.TB, dsn string, on bool) string {
	t.Helper()
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("testdb: parse mysql DSN: %v", err)
	}
	cfg.ClientFoundRows = on
	return cfg.FormatDSN()
}

// run tells this process's names from another's on the same server; seq tells
// one call's from the next within it.
var (
	run = func() string {
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		return hex.EncodeToString(b)
	}()
	seq atomic.Uint64
)

// Name returns prefix followed by a suffix unique to this run and this call,
// for the databases made here and for what a server holds outside any
// database: Postgres roles, MySQL users. The result is a valid unquoted
// identifier when prefix is one; with a prefix of up to 12 characters it fits
// the 32 characters MySQL allows a user name.
func Name(prefix string) string {
	return fmt.Sprintf("%s_%s_%d", prefix, run, seq.Add(1))
}

// Postgres creates a database of the test's own on the server dsn names and
// returns dsn naming it instead, keeping every other parameter. The database
// is dropped when t ends, WITH (FORCE) so that a connection the test left
// open does not keep it there.
func Postgres(t testing.TB, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("testdb: want a postgres:// URL for the DSN, as CI sets it (%v)", err)
	}
	name := Name("tjo_test")
	exec(t, "pgx", dsn, "CREATE DATABASE "+name)
	t.Cleanup(func() { exec(t, "pgx", dsn, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u.Path = "/" + name
	return u.String()
}

// MySQL creates a database of the test's own on the MySQL or MariaDB server
// dsn names and returns dsn with that database selected, keeping every other
// parameter (parseTime, loc). The database is dropped when t ends.
func MySQL(t testing.TB, dsn string) string {
	t.Helper()
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("testdb: parse mysql DSN: %v", err)
	}
	name := Name("tjo_test")
	exec(t, "mysql", dsn, "CREATE DATABASE "+name)
	t.Cleanup(func() { exec(t, "mysql", dsn, "DROP DATABASE IF EXISTS "+name) })
	cfg.DBName = name
	return cfg.FormatDSN()
}

// Isolate is Postgres or MySQL by driver ("pgx" or "mysql"), for a test that
// opens the DSN itself or more than once. For "sqlite" it is a new file in
// t.TempDir(), whatever dsn is, in WAL mode and with the busy timeout an
// application's SQLite has (OpenDB's withBusyTimeout), so that two handles
// on it wait for each other's writes instead of failing with SQLITE_BUSY.
func Isolate(t testing.TB, driver, dsn string) string {
	t.Helper()
	switch driver {
	case "sqlite":
		return "file:" + filepath.Join(t.TempDir(), "test.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	case "pgx":
		return Postgres(t, dsn)
	case "mysql":
		return MySQL(t, dsn)
	}
	t.Fatalf("testdb: no isolation for driver %q", driver)
	return ""
}

// Open is sql.Open on Isolate's DSN, with the handle closed when t ends. The
// close is registered after the drop, so it runs first: a pooled connection
// still open would keep MySQL's DROP DATABASE waiting on its metadata lock.
func Open(t testing.TB, driver, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver, Isolate(t, driver, dsn))
	if err != nil {
		t.Fatalf("testdb: open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// PostgresRole creates a login role, unique to the run, that may connect to
// the database dsn names (one from Postgres) and use its public schema but not
// create anything in it, and returns its name and dsn logging in as it.
// Granting it rows is the test's business. The role and what was granted to
// it are dropped when t ends, before the database is.
//
// Roles belong to the server, not to a database: a fixed name such as
// tjo_rows_only was dropped by one run while another was logged in as it.
func PostgresRole(t testing.TB, dsn string) (role, roleDSN string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("testdb: parse postgres DSN: %v", err)
	}
	role = Name("tjo_role")
	exec(t, "pgx", dsn, "CREATE ROLE "+role+" LOGIN PASSWORD 'rows'")
	t.Cleanup(func() {
		exec(t, "pgx", dsn, "DROP OWNED BY "+role)
		exec(t, "pgx", dsn, "DROP ROLE IF EXISTS "+role)
	})
	// The default since PostgreSQL 15, and what a hardened database has on
	// older servers. In the test's own database, so it changes nobody else's.
	exec(t, "pgx", dsn, "REVOKE CREATE ON SCHEMA public FROM PUBLIC")
	u.User = url.UserPassword(role, "rows")
	return role, u.String()
}

// MySQLRowsOnly creates a user, unique to the run, that may read and write
// the rows of the database dsn names (one from MySQL, with a database
// selected) and change nothing in its schema, and returns dsn logging in as
// it. It is how a production database is set up, and a Migrate that finds
// nothing to do must work for it. The user is dropped when t ends, before the
// database is.
func MySQLRowsOnly(t testing.TB, dsn string) string {
	t.Helper()
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("testdb: parse mysql DSN: %v", err)
	}
	user := Name("tjo_rows")
	exec(t, "mysql", dsn, "CREATE USER '"+user+"'@'%' IDENTIFIED BY 'rows'")
	t.Cleanup(func() { exec(t, "mysql", dsn, "DROP USER IF EXISTS '"+user+"'@'%'") })
	exec(t, "mysql", dsn, "GRANT SELECT, INSERT, UPDATE, DELETE ON `"+cfg.DBName+"`.* TO '"+user+"'@'%'")
	cfg.User, cfg.Passwd = user, "rows"
	return cfg.FormatDSN()
}

func exec(t testing.TB, driver, dsn, stmt string) {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatalf("testdb: open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(stmt); err != nil {
		t.Fatalf("testdb: %s: %v", stmt, err)
	}
}
