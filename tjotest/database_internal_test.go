package tjotest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jimmitjoo/tjo"
)

func TestParseDatabaseDSNPreservesOptionsAndSpecialPasswords(t *testing.T) {
	const specialPass = "p@ss: word"

	t.Run("postgres url", func(t *testing.T) {
		raw := "postgres://tjo:" + url.QueryEscape(specialPass) + "@db.example.internal:5432/origdb?sslmode=verify-full&sslrootcert=/etc/ssl/ca.pem&search_path=app"
		// Use standard userinfo percent-encoding for space (%20) as url.UserPassword produces.
		raw = "postgres://tjo:p%40ss%3A%20word@db.example.internal:5432/origdb?sslmode=verify-full&sslrootcert=/etc/ssl/ca.pem&search_path=app"

		pd, err := parseDatabaseDSN(raw)
		if err != nil {
			t.Fatalf("parseDatabaseDSN: %v", err)
		}
		if pd.kind != "postgres" || pd.driver != "pgx" {
			t.Fatalf("got kind=%q driver=%q, want postgres/pgx", pd.kind, pd.driver)
		}

		got := pd.withDB("tjotest_123")
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("parse rewritten postgres URL %q: %v", got, err)
		}
		if u.Path != "/tjotest_123" {
			t.Fatalf("path = %q, want /tjotest_123", u.Path)
		}
		pw, ok := u.User.Password()
		if !ok || pw != specialPass {
			t.Fatalf("password = %q (ok=%v), want %q", pw, ok, specialPass)
		}
		q := u.Query()
		if q.Get("sslmode") != "verify-full" || q.Get("sslrootcert") != "/etc/ssl/ca.pem" || q.Get("search_path") != "app" {
			t.Fatalf("query options lost: %q", u.RawQuery)
		}
		if q.Get("timezone") != "UTC" {
			t.Fatalf("default timezone = %q, want UTC", q.Get("timezone"))
		}
	})

	t.Run("postgres preserves explicit timezone", func(t *testing.T) {
		raw := "postgres://tjo:pw@localhost:5432/orig?sslmode=disable&timezone=Europe/Stockholm"
		pd, err := parseDatabaseDSN(raw)
		if err != nil {
			t.Fatalf("parseDatabaseDSN: %v", err)
		}
		u, err := url.Parse(pd.withDB("tjotest_tz"))
		if err != nil {
			t.Fatalf("url.Parse: %v", err)
		}
		if got := u.Query().Get("timezone"); got != "Europe/Stockholm" {
			t.Fatalf("explicit timezone overwritten: got %q", got)
		}
	})

	t.Run("postgresql scheme", func(t *testing.T) {
		raw := "postgresql://u:p%40ss%3A%20word@localhost:5432/orig?sslmode=require"
		pd, err := parseDatabaseDSN(raw)
		if err != nil {
			t.Fatalf("parseDatabaseDSN: %v", err)
		}
		if pd.kind != "postgres" {
			t.Fatalf("kind = %q, want postgres", pd.kind)
		}
		if !strings.Contains(pd.withDB("tjotest_456"), "/tjotest_456?sslmode=require") {
			t.Fatalf("unexpected rewritten URL: %q", pd.withDB("tjotest_456"))
		}
	})

	t.Run("mysql url", func(t *testing.T) {
		raw := "mysql://root:p%40ss%3A%20word@127.0.0.1:53306/origdb?tls=skip-verify&charset=utf8mb4&clientFoundRows=true"
		pd, err := parseDatabaseDSN(raw)
		if err != nil {
			t.Fatalf("parseDatabaseDSN: %v", err)
		}
		if pd.kind != "mysql" || pd.driver != "mysql" {
			t.Fatalf("got kind=%q driver=%q, want mysql/mysql", pd.kind, pd.driver)
		}

		rewritten := pd.withDB("tjotest_123")
		cfg, err := mysqldriver.ParseDSN(rewritten)
		if err != nil {
			t.Fatalf("ParseDSN(%q): %v", rewritten, err)
		}
		if cfg.DBName != "tjotest_123" {
			t.Fatalf("DBName = %q, want tjotest_123", cfg.DBName)
		}
		if cfg.User != "root" || cfg.Passwd != specialPass {
			t.Fatalf("user/pass = %q/%q, want root/%q", cfg.User, cfg.Passwd, specialPass)
		}
		if cfg.TLSConfig != "skip-verify" {
			t.Fatalf("TLSConfig = %q, want skip-verify", cfg.TLSConfig)
		}
		if !cfg.ClientFoundRows {
			t.Fatal("ClientFoundRows lost")
		}
		if cfg.Params["charset"] != "utf8mb4" {
			t.Fatalf("charset = %q, want utf8mb4", cfg.Params["charset"])
		}
		if !cfg.ParseTime {
			t.Fatal("ParseTime default lost")
		}

		migCfg, err := mysqldriver.ParseDSN(pd.migrateSQLDSN("tjotest_123"))
		if err != nil {
			t.Fatalf("ParseDSN(migrateSQLDSN): %v", err)
		}
		if !migCfg.MultiStatements || migCfg.Passwd != specialPass {
			t.Fatalf("migrateSQLDSN: MultiStatements=%v Passwd=%q", migCfg.MultiStatements, migCfg.Passwd)
		}
	})

	t.Run("go-sql-driver mysql dsn", func(t *testing.T) {
		raw := "root:" + specialPass + "@tcp(127.0.0.1:53306)/origdb?parseTime=true&loc=UTC&tls=skip-verify&charset=utf8mb4&clientFoundRows=true"
		pd, err := parseDatabaseDSN(raw)
		if err != nil {
			t.Fatalf("parseDatabaseDSN: %v", err)
		}
		rewritten := pd.withDB("tjotest_789")
		cfg, err := mysqldriver.ParseDSN(rewritten)
		if err != nil {
			t.Fatalf("ParseDSN(%q): %v", rewritten, err)
		}
		if cfg.DBName != "tjotest_789" {
			t.Fatalf("DBName = %q, want tjotest_789", cfg.DBName)
		}
		if cfg.Passwd != specialPass {
			t.Fatalf("Passwd = %q, want %q", cfg.Passwd, specialPass)
		}
		if cfg.TLSConfig != "skip-verify" || !cfg.ClientFoundRows || cfg.Params["charset"] != "utf8mb4" {
			t.Fatalf("options lost: tls=%q clientFoundRows=%v charset=%q", cfg.TLSConfig, cfg.ClientFoundRows, cfg.Params["charset"])
		}
	})

	t.Run("go-sql-driver mysql dsn defaults parseTime and loc", func(t *testing.T) {
		raw := "root:" + specialPass + "@tcp(127.0.0.1:53306)/origdb"
		pd, err := parseDatabaseDSN(raw)
		if err != nil {
			t.Fatalf("parseDatabaseDSN: %v", err)
		}
		cfg, err := mysqldriver.ParseDSN(pd.withDB("tjotest_defaults"))
		if err != nil {
			t.Fatalf("ParseDSN: %v", err)
		}
		if !cfg.ParseTime {
			t.Fatal("native MySQL DSN did not default ParseTime=true")
		}
		if cfg.Loc != time.UTC {
			t.Fatalf("native MySQL DSN Loc = %v, want UTC", cfg.Loc)
		}
		if cfg.Passwd != specialPass {
			t.Fatalf("Passwd = %q, want %q", cfg.Passwd, specialPass)
		}
	})

	t.Run("go-sql-driver mysql dsn respects explicit parseTime=false", func(t *testing.T) {
		raw := "root:pw@tcp(127.0.0.1:53306)/origdb?parseTime=false"
		pd, err := parseDatabaseDSN(raw)
		if err != nil {
			t.Fatalf("parseDatabaseDSN: %v", err)
		}
		cfg, err := mysqldriver.ParseDSN(pd.withDB("tjotest_noparse"))
		if err != nil {
			t.Fatalf("ParseDSN: %v", err)
		}
		if cfg.ParseTime {
			t.Fatal("explicit parseTime=false was overwritten")
		}
	})

	t.Run("errors on invalid input", func(t *testing.T) {
		for _, bad := range []string{"", "   ", "postgres:///nodb", "mysql:///nodb", "not-a-valid-dsn"} {
			if _, err := parseDatabaseDSN(bad); err == nil {
				t.Errorf("parseDatabaseDSN(%q) succeeded, want error", bad)
			}
		}
	})
}

func TestWrapCreateDBError(t *testing.T) {
	pgErr := wrapCreateDBError("postgres", errors.New("ERROR: permission denied to create database (SQLSTATE 42501)"))
	if !strings.Contains(pgErr.Error(), "CREATEDB") || !strings.Contains(pgErr.Error(), "SQLite") {
		t.Fatalf("unexpected postgres error: %v", pgErr)
	}

	myErr := wrapCreateDBError("mysql", errors.New("Error 1044 (42000): Access denied for user 'u'@'%' to database 'tjotest_1'"))
	if !strings.Contains(myErr.Error(), "CREATE") || !strings.Contains(myErr.Error(), "SQLite") {
		t.Fatalf("unexpected mysql error: %v", myErr)
	}

	other := errors.New("connection refused")
	if got := wrapCreateDBError("postgres", other); !errors.Is(got, other) {
		t.Fatalf("unrelated error should pass through, got %v", got)
	}
}

func TestRewriteMySQLViewDDL(t *testing.T) {
	in := "CREATE ALGORITHM=UNDEFINED DEFINER=`root`@`%` SQL SECURITY DEFINER VIEW `active_items` AS select `tjotest_tpl_abc123`.`items`.`id` AS `id` from `tjotest_tpl_abc123`.`items`"
	out := rewriteMySQLViewDDL(in, "tjotest_tpl_abc123", "tjotest_999")
	if strings.Contains(strings.ToUpper(out), "DEFINER=") {
		t.Fatalf("DEFINER not stripped: %s", out)
	}
	if !strings.Contains(out, "SQL SECURITY INVOKER") {
		t.Fatalf("SQL SECURITY INVOKER missing: %s", out)
	}
	if strings.Contains(out, "tjotest_tpl_abc123") {
		t.Fatalf("template schema still referenced: %s", out)
	}
	if !strings.Contains(out, "`tjotest_999`.`items`") {
		t.Fatalf("destination schema not substituted: %s", out)
	}
}

func TestSweepPreservesLockedStaleDatabaseAndDropsWhenUnlocked(t *testing.T) {
	engines := []struct {
		name string
		env  string
	}{
		{name: "postgres", env: "TJO_TEST_POSTGRES_DSN"},
		{name: "mysql", env: "TJO_TEST_MYSQL_DSN"},
		{name: "mariadb", env: "TJO_TEST_MARIADB_DSN"},
	}

	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			dsn := os.Getenv(eng.env)
			if dsn == "" {
				t.Skip(eng.env + " is not set")
			}

			pd, err := parseDatabaseDSN(dsn)
			if err != nil {
				t.Fatalf("parseDatabaseDSN: %v", err)
			}
			adminDB, err := sql.Open(pd.driver, pd.adminDSN)
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			defer adminDB.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			// 1. Stale per-test DB whose liveness lock is held MUST survive sweep.
			staleTS := time.Now().Add(-2 * time.Hour).Unix()
			staleName := fmt.Sprintf("%s%d_%s", testDBPrefix, staleTS, randHex(4))
			if _, err := adminDB.ExecContext(ctx, "CREATE DATABASE "+quoteIdent(pd.kind, staleName)); err != nil {
				t.Fatalf("create stale test db: %v", err)
			}
			t.Cleanup(func() {
				dCtx, dCancel := context.WithTimeout(context.Background(), cleanupTimeout)
				defer dCancel()
				stmt := "DROP DATABASE IF EXISTS " + quoteIdent(pd.kind, staleName)
				if pd.kind == "postgres" {
					stmt += " WITH (FORCE)"
				}
				_, _ = adminDB.ExecContext(dCtx, stmt)
			})

			liveConn, releaseLive, err := acquireLivenessLock(ctx, adminDB, pd.kind, "tjotest:db:"+staleName)
			if err != nil {
				t.Fatalf("acquireLivenessLock: %v", err)
			}

			sweepStaleDatabases(ctx, adminDB, pd, "", time.Now(), staleDBAge, staleTemplateAge)
			if !databaseExists(t, ctx, adminDB, pd.kind, staleName) {
				releaseLive()
				_ = liveConn.Close()
				t.Fatalf("stale database %s was dropped while its liveness lock was held", staleName)
			}

			// Release the liveness lock: next sweep MUST drop it.
			releaseLive()
			_ = liveConn.Close()

			sweepStaleDatabases(ctx, adminDB, pd, "", time.Now(), staleDBAge, staleTemplateAge)
			if databaseExists(t, ctx, adminDB, pd.kind, staleName) {
				t.Fatalf("stale database %s survived sweep after liveness lock was released", staleName)
			}

			// 2. Old unused template DB is kept when named by keepTemplate and
			// dropped once unlocked and not kept.
			oldTpl := pgTemplatePrefix + "old_" + randHex(4)
			if _, err := adminDB.ExecContext(ctx, "CREATE DATABASE "+quoteIdent(pd.kind, oldTpl)); err != nil {
				t.Fatalf("create old template db: %v", err)
			}
			t.Cleanup(func() {
				dCtx, dCancel := context.WithTimeout(context.Background(), cleanupTimeout)
				defer dCancel()
				stmt := "DROP DATABASE IF EXISTS " + quoteIdent(pd.kind, oldTpl)
				if pd.kind == "postgres" {
					stmt += " WITH (FORCE)"
				}
				_, _ = adminDB.ExecContext(dCtx, stmt)
			})
			oldTime := time.Now().Add(-48 * time.Hour).Unix()
			if pd.kind == "postgres" {
				if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("COMMENT ON DATABASE %s IS 'tjotest_at=%d'", quoteIdent("postgres", oldTpl), oldTime)); err != nil {
					t.Fatalf("comment old template: %v", err)
				}
			} else {
				if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("CREATE TABLE %s.%s (created_at BIGINT NOT NULL)", quoteIdent("mysql", oldTpl), quoteIdent("mysql", mysqlReadyTable))); err != nil {
					t.Fatalf("create ready table: %v", err)
				}
				if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s.%s (created_at) VALUES (?)", quoteIdent("mysql", oldTpl), quoteIdent("mysql", mysqlReadyTable)), oldTime); err != nil {
					t.Fatalf("insert old timestamp: %v", err)
				}
			}

			// Kept when it matches keepTemplate.
			sweepStaleDatabases(ctx, adminDB, pd, oldTpl, time.Now(), staleDBAge, staleTemplateAge)
			if !databaseExists(t, ctx, adminDB, pd.kind, oldTpl) {
				t.Fatalf("template %s was dropped even though keepTemplate named it", oldTpl)
			}

			// Dropped when not kept and not locked.
			sweepStaleDatabases(ctx, adminDB, pd, "tjotest_tpl_other", time.Now(), staleDBAge, staleTemplateAge)
			if databaseExists(t, ctx, adminDB, pd.kind, oldTpl) {
				t.Fatalf("old unused template %s survived sweep", oldTpl)
			}

			// 3. On MySQL/MariaDB, a partial template without _tjotest_ready is
			// rebuilt cleanly on demand.
			if pd.kind == "mysql" {
				partialMigs := fstest.MapFS{
					"1_partial.up.sql": {Data: []byte(fmt.Sprintf(
						"-- partial_%s\nCREATE TABLE recovered (id INT PRIMARY KEY) ENGINE=InnoDB;",
						randHex(4),
					))},
				}
				hash, _, err := migrationsHash(partialMigs)
				if err != nil {
					t.Fatalf("migrationsHash: %v", err)
				}
				partialTpl := pgTemplatePrefix + hash
				if _, err := adminDB.ExecContext(ctx, "CREATE DATABASE "+quoteIdent("mysql", partialTpl)); err != nil {
					t.Fatalf("create partial template: %v", err)
				}
				t.Cleanup(func() {
					dCtx, dCancel := context.WithTimeout(context.Background(), cleanupTimeout)
					defer dCancel()
					_, _ = adminDB.ExecContext(dCtx, "DROP DATABASE IF EXISTS "+quoteIdent("mysql", partialTpl))
				})
				if err := ensureTemplateDatabase(ctx, adminDB, pd, partialTpl, partialMigs); err != nil {
					t.Fatalf("ensureTemplateDatabase failed to recover partial template: %v", err)
				}
				var tblCount int
				if err := adminDB.QueryRowContext(ctx,
					"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name IN ('recovered', ?)",
					partialTpl, mysqlReadyTable,
				).Scan(&tblCount); err != nil {
					t.Fatalf("check recovered tables: %v", err)
				}
				if tblCount != 2 {
					t.Fatalf("recovered template table count = %d, want 2", tblCount)
				}
			}
		})
	}
}

func TestTemplateBuiltOnceAcrossParallelTests(t *testing.T) {
	engines := []struct {
		name string
		env  string
		sql  string
	}{
		{
			name: "postgres",
			env:  "TJO_TEST_POSTGRES_DSN",
			sql:  "CREATE TABLE once_items (id SERIAL PRIMARY KEY, name TEXT NOT NULL);",
		},
		{
			name: "mysql",
			env:  "TJO_TEST_MYSQL_DSN",
			sql:  "CREATE TABLE once_items (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(100) NOT NULL) ENGINE=InnoDB;",
		},
		{
			name: "mariadb",
			env:  "TJO_TEST_MARIADB_DSN",
			sql:  "CREATE TABLE once_items (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(100) NOT NULL) ENGINE=InnoDB;",
		},
	}

	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			dsn := os.Getenv(eng.env)
			if dsn == "" {
				t.Skip(eng.env + " is not set")
			}

			// Unique comment forces a fresh template hash for this test run so
			// we observe the exact build count from scratch.
			nonce := randHex(6)
			migs := fstest.MapFS{
				"1_once.up.sql": {Data: []byte("-- nonce=" + nonce + "\n" + eng.sql)},
			}
			hash, _, err := migrationsHash(migs)
			if err != nil {
				t.Fatalf("migrationsHash: %v", err)
			}
			tplName := pgTemplatePrefix + hash

			pd, err := parseDatabaseDSN(dsn)
			if err != nil {
				t.Fatalf("parseDatabaseDSN: %v", err)
			}
			t.Cleanup(func() {
				adminDB, err := sql.Open(pd.driver, pd.adminDSN)
				if err != nil {
					return
				}
				defer adminDB.Close()
				dCtx, dCancel := context.WithTimeout(context.Background(), cleanupTimeout)
				defer dCancel()
				stmt := "DROP DATABASE IF EXISTS " + quoteIdent(pd.kind, tplName)
				if pd.kind == "postgres" {
					stmt += " WITH (FORCE)"
				}
				_, _ = adminDB.ExecContext(dCtx, stmt)
				readyTemplates.Delete(pd.serverKey + "|" + tplName)
			})

			before := templateBuildCount.Load()
			t.Run("parallel", func(t *testing.T) {
				for range 6 {
					t.Run("sub", func(t *testing.T) {
						t.Parallel()
						app := New(t,
							WithDatabase(dsn),
							func(g *tjo.Tjo) { g.Migrations = migs },
						)
						var cnt int
						if err := app.Data.DB.Pool.QueryRow("SELECT COUNT(*) FROM once_items").Scan(&cnt); err != nil {
							t.Fatalf("query once_items: %v", err)
						}
					})
				}
			})
			built := templateBuildCount.Load() - before
			if built != 1 {
				t.Fatalf("template built %d times across 6 parallel subtests, want 1", built)
			}
		})
	}
}

func TestPostgresMissingCreateDBPrivilegeGivesClearError(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}

	pd, err := parseDatabaseDSN(dsn)
	if err != nil {
		t.Fatalf("parseDatabaseDSN: %v", err)
	}
	adminDB, err := sql.Open("pgx", pd.adminDSN)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer adminDB.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	role := "tjotest_nocreatedb_" + randHex(4)
	pass := "p@ss: word"
	if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN NOCREATEDB PASSWORD '%s'", quoteIdent("postgres", role), pass)); err != nil {
		t.Skipf("admin role cannot create test role (skipping live privilege check): %v", err)
	}
	t.Cleanup(func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer dCancel()
		_, _ = adminDB.ExecContext(dCtx, "DROP ROLE IF EXISTS "+quoteIdent("postgres", role))
	})

	unprivURL := *pd.pgURL
	unprivURL.User = url.UserPassword(role, pass)
	unprivPD, err := parseDatabaseDSN(unprivURL.String())
	if err != nil {
		t.Fatalf("parseDatabaseDSN(unpriv): %v", err)
	}
	unprivDB, err := sql.Open("pgx", unprivPD.adminDSN)
	if err != nil {
		t.Fatalf("sql.Open(unpriv): %v", err)
	}
	defer unprivDB.Close()

	err = createAndCloneTestDB(ctx, unprivDB, unprivPD, testDBPrefix+"priv_"+randHex(4), "")
	if err == nil {
		t.Fatal("expected error for NOCREATEDB role, got nil")
	}
	if !strings.Contains(err.Error(), "CREATEDB") || !strings.Contains(err.Error(), "SQLite") {
		t.Fatalf("expected actionable CREATEDB/SQLite error, got: %v", err)
	}
}

func databaseExists(t *testing.T, ctx context.Context, adminDB *sql.DB, kind, name string) bool {
	t.Helper()
	if kind == "postgres" {
		var exists bool
		if err := adminDB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
			t.Fatalf("check pg_database(%s): %v", name, err)
		}
		return exists
	}
	var cnt int
	if err := adminDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = ?", name).Scan(&cnt); err != nil {
		t.Fatalf("check information_schema.schemata(%s): %v", name, err)
	}
	return cnt > 0
}
