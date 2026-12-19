package testdb

import (
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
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

// Two tests on one server each see only their own tables, as two runs at once
// do, and what a test was given is gone when it ends.
func TestEachCallIsItsOwnAndIsDroppedAfter(t *testing.T) {
	for _, tc := range []struct{ name, env, driver, exists string }{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", `SELECT COUNT(*) FROM pg_database WHERE datname = $1`},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", `SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = ?`},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql", `SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = ?`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("%s is not set", tc.env)
			}
			var names []string
			t.Run("two at once", func(t *testing.T) {
				a, b := Isolate(t, tc.driver, dsn), Isolate(t, tc.driver, dsn)
				names = append(names, nameIn(t, tc.driver, a), nameIn(t, tc.driver, b))

				dbA, dbB := open(t, tc.driver, a), open(t, tc.driver, b)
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

			admin := open(t, tc.driver, dsn)
			for _, n := range names {
				var count int
				if err := admin.QueryRow(tc.exists, n).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count != 0 {
					t.Errorf("%s is still there after its test ended", n)
				}
			}
		})
	}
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

func nameIn(t *testing.T, driver, dsn string) string {
	t.Helper()
	var name string
	if driver == "pgx" {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		name = strings.TrimPrefix(u.Path, "/")
	} else {
		cfg, err := mysqldriver.ParseDSN(dsn)
		if err != nil {
			t.Fatal(err)
		}
		name = cfg.DBName
	}
	if !strings.HasPrefix(name, "tjo_test_") {
		t.Fatalf("database %q is not one of ours", name)
	}
	return name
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
