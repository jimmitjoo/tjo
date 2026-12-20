package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
	"github.com/jimmitjoo/tjo/internal/testdb"
	_ "modernc.org/sqlite"
)

// Regression (#344): tjo make auth wrote a single PostgreSQL-only down
// migration ("DROP TABLE IF EXISTS users CASCADE; ...") for every dialect,
// which failed with a syntax error on SQLite and foreign-key errors on MySQL
// and MariaDB, leaving schema_migrations dirty on migrate down and reset.
func TestMakeAuthMigrationsUpDownUpOnSQLite(t *testing.T) {
	appDir := filepath.Join(t.TempDir(), "authmig")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatalf("read env.txt: %v", err)
	}
	dbPath := filepath.Join(appDir, "data", "authmig.db")
	envContent := strings.ReplaceAll(string(envTpl), "${APP_NAME}", "authmig")
	envContent = strings.ReplaceAll(envContent, "${KEY}", "0123456789abcdef0123456789abcdef")
	envContent = strings.ReplaceAll(envContent, "DATABASE_TYPE=", "DATABASE_TYPE=sqlite")
	envContent = strings.ReplaceAll(envContent, "DATABASE_NAME=", "DATABASE_NAME="+dbPath)
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DATABASE_TYPE", "sqlite")
	t.Setenv("DATABASE_NAME", dbPath)
	origAppURL := appUrl
	appUrl = "authmig"
	t.Cleanup(func() { appUrl = origAppURL })

	origCfg := cfg
	cfg = &core.CLIConfig{
		RootPath: appDir,
		DBType:   "sqlite",
		Config: &config.Config{
			Database: config.DatabaseConfig{Type: "sqlite", Name: dbPath},
		},
	}
	t.Cleanup(func() { cfg = origCfg })

	t.Chdir(appDir)
	updateSource()

	// doAuth writes up + down migrations and runs doMigrate("up", "").
	if err := doAuth(); err != nil {
		t.Fatalf("doAuth: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tableExists := func(name string) bool {
		t.Helper()
		var got string
		err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&got)
		return err == nil && got == name
	}

	if !tableExists("users") || !tableExists("tokens") {
		t.Fatalf("after doAuth: users=%v tokens=%v, want both true", tableExists("users"), tableExists("tokens"))
	}

	// migrate down must cleanly remove the auth tables and leave schema_migrations clean.
	if err := doMigrate("down", "1"); err != nil {
		t.Fatalf("doMigrate down 1: %v", err)
	}
	for _, tbl := range []string{"users", "tokens", "remember_tokens"} {
		if tableExists(tbl) {
			t.Errorf("after migrate down: table %s still exists", tbl)
		}
	}
	var dirtyCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE dirty != 0`).Scan(&dirtyCount); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if dirtyCount != 0 {
		t.Fatalf("schema_migrations has %d dirty row(s) after down", dirtyCount)
	}

	// migrate up again and migrate reset must both succeed cleanly.
	if err := doMigrate("up", ""); err != nil {
		t.Fatalf("doMigrate up (second time): %v", err)
	}
	if !tableExists("users") || !tableExists("tokens") {
		t.Fatalf("after second up: users=%v tokens=%v, want both true", tableExists("users"), tableExists("tokens"))
	}
	if err := doMigrate("reset", ""); err != nil {
		t.Fatalf("doMigrate reset: %v", err)
	}
	if !tableExists("users") || !tableExists("tokens") {
		t.Fatalf("after reset: users=%v tokens=%v, want both true", tableExists("users"), tableExists("tokens"))
	}
}

// Regression (#344): the auth up and down migration templates apply, roll back
// cleanly (without leaving schema_migrations dirty), and reapply on SQLite,
// PostgreSQL, MySQL, and MariaDB.
func TestAuthMigrationsUpDownUpAcrossDialects(t *testing.T) {
	cases := []struct {
		name      string
		envKey    string
		sqlDriver string
		dbType    string
		tableSQL  string
		migratePF string
	}{
		{
			name:      "sqlite",
			sqlDriver: "sqlite",
			dbType:    "sqlite",
			tableSQL:  `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('users','tokens','remember_tokens')`,
			migratePF: "sqlite://",
		},
		{
			name:      "postgres",
			envKey:    "TJO_TEST_POSTGRES_DSN",
			sqlDriver: "pgx",
			dbType:    "postgres",
			tableSQL:  `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name IN ('users','tokens','remember_tokens')`,
		},
		{
			name:      "mysql",
			envKey:    "TJO_TEST_MYSQL_DSN",
			sqlDriver: "mysql",
			dbType:    "mysql",
			tableSQL:  `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name IN ('users','tokens','remember_tokens')`,
			migratePF: "mysql://",
		},
		{
			name:      "mariadb",
			envKey:    "TJO_TEST_MARIADB_DSN",
			sqlDriver: "mysql",
			dbType:    "mariadb",
			tableSQL:  `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name IN ('users','tokens','remember_tokens')`,
			migratePF: "mysql://",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sqlDSN, migrateDSN string
			if tc.envKey == "" {
				p := filepath.Join(t.TempDir(), "auth.db")
				sqlDSN = p + "?_pragma=foreign_keys(1)"
				migrateDSN = tc.migratePF + sqlDSN
			} else {
				raw := os.Getenv(tc.envKey)
				if raw == "" {
					t.Skipf("%s not set", tc.envKey)
				}
				sqlDSN = testdb.Isolate(t, tc.sqlDriver, raw)
				if tc.sqlDriver == "mysql" && !strings.Contains(sqlDSN, "multiStatements=") {
					if strings.Contains(sqlDSN, "?") {
						sqlDSN += "&multiStatements=true"
					} else {
						sqlDSN += "?multiStatements=true"
					}
				}
				migrateDSN = tc.migratePF + sqlDSN
			}

			rootDir := t.TempDir()
			migDir := filepath.Join(rootDir, "migrations")
			if err := os.MkdirAll(migDir, 0o755); err != nil {
				t.Fatal(err)
			}
			dialect := migrationDialect(tc.dbType)
			if err := copyFileFromTemplate("templates/migrations/auth_tables."+dialect+".up.sql", filepath.Join(migDir, "1_create_auth_tables.up.sql")); err != nil {
				t.Fatalf("copy up template: %v", err)
			}
			if err := copyFileFromTemplate("templates/migrations/auth_tables."+dialect+".down.sql", filepath.Join(migDir, "1_create_auth_tables.down.sql")); err != nil {
				t.Fatalf("copy down template: %v", err)
			}

			db, err := sql.Open(tc.sqlDriver, sqlDSN)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			if err := core.MigrateUp(context.Background(), rootDir, migrateDSN); err != nil {
				t.Fatalf("MigrateUp (1): %v", err)
			}
			var n int
			if err := db.QueryRow(tc.tableSQL).Scan(&n); err != nil || n != 2 {
				t.Fatalf("after up (1): auth tables = %d, err=%v; want 2", n, err)
			}

			if err := core.MigrateDownAll(context.Background(), rootDir, migrateDSN); err != nil {
				t.Fatalf("MigrateDownAll: %v", err)
			}
			if err := db.QueryRow(tc.tableSQL).Scan(&n); err != nil || n != 0 {
				t.Fatalf("after down: auth tables = %d, err=%v; want 0", n, err)
			}
			var dirtyCount int
			dirtySQL := `SELECT COUNT(*) FROM schema_migrations WHERE dirty != 0`
			if tc.dbType == "postgres" {
				dirtySQL = `SELECT COUNT(*) FROM schema_migrations WHERE dirty`
			}
			if err := db.QueryRow(dirtySQL).Scan(&dirtyCount); err != nil {
				t.Fatalf("query schema_migrations: %v", err)
			}
			if dirtyCount != 0 {
				t.Fatalf("after down: schema_migrations has %d dirty row(s)", dirtyCount)
			}

			if err := core.MigrateUp(context.Background(), rootDir, migrateDSN); err != nil {
				t.Fatalf("MigrateUp (2): %v", err)
			}
			if err := db.QueryRow(tc.tableSQL).Scan(&n); err != nil || n != 2 {
				t.Fatalf("after up (2): auth tables = %d, err=%v; want 2", n, err)
			}
		})
	}
}
