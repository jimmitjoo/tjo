package testdb

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestNamesDoNotRepeat(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		n := Name("tjo_test")
		if seen[n] {
			t.Fatalf("%s twice", n)
		}
		seen[n] = true
		if len(n) > 32 {
			t.Fatalf("%s is longer than MySQL allows a user name", n)
		}
	}
}

// ForEach runs SQLite always and each server only where its variable is set,
// under the names the suites already use.
func TestForEachRunsTheEnginesWhoseDSNIsSet(t *testing.T) {
	all := []struct{ name, env string }{
		{"sqlite", ""},
		{"postgres", "TJO_TEST_POSTGRES_DSN"},
		{"mysql", "TJO_TEST_MYSQL_DSN"},
		{"mysql-foundrows", "TJO_TEST_MYSQL_DSN"},
		{"mariadb", "TJO_TEST_MARIADB_DSN"},
		{"mariadb-foundrows", "TJO_TEST_MARIADB_DSN"},
	}
	want := func() []string {
		var names []string
		for _, e := range all {
			if e.env == "" || os.Getenv(e.env) != "" {
				names = append(names, e.name)
			}
		}
		return names
	}
	ran := func(t *testing.T) []string {
		var names []string
		ForEach(t, func(t *testing.T, e Engine) { names = append(names, e.Name) })
		return names
	}

	t.Run("as set", func(t *testing.T) {
		if got, want := ran(t), want(); !slices.Equal(got, want) {
			t.Errorf("ran %v, want %v", got, want)
		}
	})
	t.Run("none set", func(t *testing.T) {
		for _, e := range all[1:] {
			t.Setenv(e.env, "")
		}
		if got := ran(t); !slices.Equal(got, []string{"sqlite"}) {
			t.Errorf("ran %v with no server set, want [sqlite]", got)
		}
	})
}

// Two tests on one server each see only their own tables, as two runs at once
// do, and what a test was given is gone when it ends.
func TestEachOpenIsItsOwnAndIsDroppedAfter(t *testing.T) {
	ForEach(t, func(t *testing.T, e Engine) {
		var names []string
		t.Run("two at once", func(t *testing.T) {
			dbA, dbB := e.Open(t), e.Open(t)
			names = append(names, ownName(t, e, dbA), ownName(t, e, dbB))
			if names[0] == names[1] {
				t.Fatalf("both are %s", names[0])
			}
			if _, err := dbA.Exec(`CREATE TABLE tjo_jobs (id INT PRIMARY KEY)`); err != nil {
				t.Fatal(err)
			}
			if _, err := dbB.Exec(`DROP TABLE IF EXISTS tjo_jobs`); err != nil {
				t.Fatal(err)
			}
			if _, err := dbA.Exec(`INSERT INTO tjo_jobs (id) VALUES (1)`); err != nil {
				t.Fatalf("the other test's DROP reached this one's table: %v", err)
			}
		})
		for _, n := range names {
			if stillThere(t, e, n) {
				t.Errorf("%s is still there after its test ended", n)
			}
		}
	})
}

// With clientFoundRows=true MySQL counts the rows an UPDATE matched, and
// without it the rows it changed; the other engines always count matched rows.
// An UPDATE that changes nothing tells the two apart (#225, #439).
func TestFoundRowsVariantCountsFoundRows(t *testing.T) {
	ForEach(t, func(t *testing.T, e Engine) {
		db := e.Open(t)
		for _, stmt := range []string{
			`CREATE TABLE things (id INT PRIMARY KEY, v INT NOT NULL)`,
			`INSERT INTO things (id, v) VALUES (1, 7)`,
		} {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		res, err := db.Exec(`UPDATE things SET v = 7 WHERE id = 1`)
		if err != nil {
			t.Fatal(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			t.Fatal(err)
		}
		want := int64(1)
		if e.Kind == KindMySQL && !e.FoundRows {
			want = 0
		}
		if n != want {
			t.Errorf("an UPDATE that changed nothing affected %d rows, want %d", n, want)
		}
	})
}

// A role reads what it was granted, may not create, and is gone after.
func TestPostgresRoleReadsWhatItIsGrantedAndIsDroppedAfter(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	var role string
	t.Run("role", func(t *testing.T) {
		own := Postgres(t, dsn)
		owner := open(t, "pgx", own)
		if _, err := owner.Exec(`CREATE TABLE things (id INT PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		var roleDSN string
		role, roleDSN = PostgresRole(t, own)
		if _, err := owner.Exec(`GRANT SELECT ON things TO ` + role); err != nil {
			t.Fatal(err)
		}
		var n int
		asRole := open(t, "pgx", roleDSN)
		if err := asRole.QueryRow(`SELECT COUNT(*) FROM things`).Scan(&n); err != nil {
			t.Fatalf("the role cannot read what it was granted: %v", err)
		}
		if _, err := asRole.Exec(`CREATE TABLE mine (id INT)`); err == nil {
			t.Fatal("the role could create a table")
		}
	})
	var count int
	if err := open(t, "pgx", dsn).QueryRow(`SELECT COUNT(*) FROM pg_roles WHERE rolname = $1`, role).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("role %s is still there after its test ended", role)
	}
}

// ownName is the name of the database db is on, as the database reports it:
// the file on SQLite.
func ownName(t *testing.T, e Engine, db *sql.DB) string {
	t.Helper()
	var name string
	var err error
	switch e.Kind {
	case KindSQLite:
		err = db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&name)
	case KindPostgres:
		err = db.QueryRow(`SELECT current_database()`).Scan(&name)
	case KindMySQL:
		err = db.QueryRow(`SELECT DATABASE()`).Scan(&name)
	}
	if err != nil {
		t.Fatal(err)
	}
	if e.Kind != KindSQLite && !strings.HasPrefix(name, "tjo_test_") {
		t.Fatalf("database %q is not one of ours", name)
	}
	return name
}

// stillThere asks the server, or the file system, whether name exists.
func stillThere(t *testing.T, e Engine, name string) bool {
	t.Helper()
	if e.Kind == KindSQLite {
		_, err := os.Stat(name)
		return !errors.Is(err, fs.ErrNotExist)
	}
	query := `SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = ?`
	if e.Kind == KindPostgres {
		query = `SELECT COUNT(*) FROM pg_database WHERE datname = $1`
	}
	var count int
	if err := open(t, e.Driver, e.dsn).QueryRow(query, name).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count != 0
}

func open(t *testing.T, driver, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
