// Package testdb gives each test a database of its own, with a random name,
// on the shared servers the TJO_TEST_*_DSN variables name: CREATE DATABASE
// tjo_test_<random> on PostgreSQL, MySQL and MariaDB alike, dropped when the
// test ends. (SQLite tests need nothing from here: a file in t.TempDir() is
// already theirs alone.)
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
	"sync/atomic"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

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
// opens the DSN itself or more than once.
func Isolate(t testing.TB, driver, dsn string) string {
	t.Helper()
	switch driver {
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
