package main

import (
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// TestStarterMigrationsUpDownUpAcrossEngines scaffolds every starter template
// with each supported database engine, adds `make auth` (and `make session` on
// PostgreSQL, MySQL, and MariaDB), and verifies migrate up -> down all -> up
// leaves every expected table absent after down, schema_migrations clean, and
// every expected table back after up.
//
// SQLite runs always (including under -short). PostgreSQL, MySQL, and MariaDB
// run when their TJO_TEST_*_DSN environment variable is set and -short is not
// passed (the dedicated CI step runs this test without -short).
func TestStarterMigrationsUpDownUpAcrossEngines(t *testing.T) {
	starters := []struct {
		name           string
		wantMigrations int
		tables         []string
	}{
		{name: "default", wantMigrations: 0},
		{name: "api", wantMigrations: 0},
		{name: "blog", wantMigrations: 1, tables: []string{"posts"}},
		{name: "saas", wantMigrations: 1, tables: []string{"teams", "team_members", "subscriptions"}},
		{name: "shop", wantMigrations: 4, tables: []string{"products", "product_variants", "orders", "order_lines", "customers"}},
		{name: "inertia", wantMigrations: 1, tables: []string{"tasks"}},
	}

	engines := []struct {
		name      string
		dbType    string
		sqlDriver string
		envKey    string
	}{
		{name: "sqlite", dbType: "sqlite", sqlDriver: "sqlite"},
		{name: "postgres", dbType: "postgres", sqlDriver: "pgx", envKey: "TJO_TEST_POSTGRES_DSN"},
		{name: "mysql", dbType: "mysql", sqlDriver: "mysql", envKey: "TJO_TEST_MYSQL_DSN"},
		{name: "mariadb", dbType: "mariadb", sqlDriver: "mysql", envKey: "TJO_TEST_MARIADB_DSN"},
	}

	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			var rawDSN string
			if eng.envKey != "" {
				if testing.Short() {
					t.Skip("external database matrix runs without -short")
				}
				rawDSN = os.Getenv(eng.envKey)
				if rawDSN == "" {
					t.Skipf("%s not set", eng.envKey)
				}
			}

			for _, st := range starters {
				t.Run(st.name, func(t *testing.T) {
					root := filepath.Join(t.TempDir(), "app")
					require.NoError(t, extractSkeleton(root))

					dbCfg, sqlDSN := prepareIsolatedEngineDB(t, root, eng.dbType, eng.sqlDriver, rawDSN)
					writeEngineEnv(t, root, dbCfg)
					setEngineEnv(t, dbCfg)

					origAppURL := appUrl
					appUrl = "app"
					t.Cleanup(func() { appUrl = origAppURL })

					origCfg := cfg
					cfg = &core.CLIConfig{
						RootPath: root,
						DBType:   dbCfg.Type,
						Config:   &config.Config{Database: dbCfg},
					}
					t.Cleanup(func() { cfg = origCfg })

					t.Chdir(root)
					updateSource()

					if st.name != "default" {
						require.NoError(t, applyStarterTemplate(st.name, "app"))
					}

					// doAuth creates auth migrations and runs doMigrate("up", "").
					require.NoError(t, doAuth())
					wantMigrations := st.wantMigrations + 1

					expectedTables := append([]string{}, st.tables...)
					expectedTables = append(expectedTables, "users", "tokens")

					// TODO(#390): run doSession() on SQLite as well once
					// templates/migrations/sqlite_session.sql exists.
					if eng.dbType != "sqlite" {
						require.NoError(t, doSession())
						wantMigrations++
						expectedTables = append(expectedTables, "sessions")
					}

					// Every .up.sql and .down.sql must share one numeric version
					// prefix (otherwise down all still executes orphan .down.sql
					// files that sorted before .up.sql, masking single-step rollback
					// bugs like #257).
					assertMigrationPairs(t, filepath.Join(root, "migrations"), wantMigrations)

					db, err := sql.Open(eng.sqlDriver, sqlDSN)
					require.NoError(t, err)
					// Registered after testdb.Isolate so db.Close runs before DROP DATABASE.
					t.Cleanup(func() { _ = db.Close() })

					expectTables := func(want bool, phase string) {
						t.Helper()
						for _, tbl := range expectedTables {
							got := tableExistsOnEngine(t, db, eng.dbType, tbl)
							assert.Equal(t, want, got, "%s/%s %s: table %s", eng.name, st.name, phase, tbl)
						}
					}

					// Phase 1: all starter + auth (+ session) migrations applied.
					expectTables(true, "after initial up")

					// Phase 2: migrate down all drops every table cleanly without dirtying schema_migrations.
					require.NoError(t, doMigrate("down", "all"))
					expectTables(false, "after down all")
					assertCleanSchemaMigrations(t, db, eng.dbType)

					// Phase 3: migrate up reapplies every migration cleanly.
					require.NoError(t, doMigrate("up", ""))
					expectTables(true, "after second up")
					assertCleanSchemaMigrations(t, db, eng.dbType)
				})
			}
		})
	}
}

func prepareIsolatedEngineDB(t *testing.T, root, dbType, sqlDriver, rawDSN string) (config.DatabaseConfig, string) {
	t.Helper()

	switch dbType {
	case "sqlite":
		dbPath := filepath.Join(root, "data", "app.sqlite")
		require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
		return config.DatabaseConfig{
			Type: "sqlite",
			Name: dbPath,
		}, dbPath

	case "postgres":
		isoDSN := testdb.Postgres(t, rawDSN)
		u, err := url.Parse(isoDSN)
		require.NoError(t, err)
		port := 5432
		if p := u.Port(); p != "" {
			port, err = strconv.Atoi(p)
			require.NoError(t, err)
		}
		pass, _ := u.User.Password()
		sslMode := u.Query().Get("sslmode")
		if sslMode == "" {
			sslMode = "disable"
		}
		return config.DatabaseConfig{
			Type:     "postgres",
			Host:     u.Hostname(),
			Port:     port,
			User:     u.User.Username(),
			Password: pass,
			Name:     strings.TrimPrefix(u.Path, "/"),
			SSLMode:  sslMode,
		}, isoDSN

	case "mysql", "mariadb":
		isoDSN := testdb.MySQL(t, rawDSN)
		parsed, err := mysqldriver.ParseDSN(isoDSN)
		require.NoError(t, err)
		host, portStr, err := net.SplitHostPort(parsed.Addr)
		require.NoError(t, err)
		port, err := strconv.Atoi(portStr)
		require.NoError(t, err)
		return config.DatabaseConfig{
			Type:     dbType,
			Host:     host,
			Port:     port,
			User:     parsed.User,
			Password: parsed.Passwd,
			Name:     parsed.DBName,
		}, isoDSN

	default:
		t.Fatalf("unsupported test engine %q", dbType)
		return config.DatabaseConfig{}, ""
	}
}

func writeEngineEnv(t *testing.T, root string, dbCfg config.DatabaseConfig) {
	t.Helper()
	envTpl, err := templateFS.ReadFile("templates/env.txt")
	require.NoError(t, err)

	content := string(envTpl)
	content = strings.ReplaceAll(content, "${APP_NAME}", "app")
	content = strings.ReplaceAll(content, "${KEY}", "0123456789abcdef0123456789abcdef")
	content = strings.ReplaceAll(content, "DATABASE_TYPE=", "DATABASE_TYPE="+dbCfg.Type)
	content = strings.ReplaceAll(content, "DATABASE_HOST=", "DATABASE_HOST="+dbCfg.Host)
	if dbCfg.Port != 0 {
		content = strings.ReplaceAll(content, "DATABASE_PORT=", fmt.Sprintf("DATABASE_PORT=%d", dbCfg.Port))
	}
	content = strings.ReplaceAll(content, "DATABASE_NAME=", "DATABASE_NAME="+dbCfg.Name)
	content = strings.ReplaceAll(content, "DATABASE_USER=", "DATABASE_USER="+dbCfg.User)
	content = strings.ReplaceAll(content, "DATABASE_PASS=", "DATABASE_PASS="+dbCfg.Password)
	content = strings.ReplaceAll(content, "DATABASE_SSL_MODE=", "DATABASE_SSL_MODE="+dbCfg.SSLMode)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".env"), []byte(content), 0o600))
}

func setEngineEnv(t *testing.T, dbCfg config.DatabaseConfig) {
	t.Helper()
	t.Setenv("DATABASE_TYPE", dbCfg.Type)
	t.Setenv("DATABASE_HOST", dbCfg.Host)
	if dbCfg.Port != 0 {
		t.Setenv("DATABASE_PORT", strconv.Itoa(dbCfg.Port))
	} else {
		t.Setenv("DATABASE_PORT", "")
	}
	t.Setenv("DATABASE_NAME", dbCfg.Name)
	t.Setenv("DATABASE_USER", dbCfg.User)
	t.Setenv("DATABASE_PASS", dbCfg.Password)
	t.Setenv("DATABASE_SSL_MODE", dbCfg.SSLMode)
}

func tableExistsOnEngine(t *testing.T, db *sql.DB, dbType, table string) bool {
	t.Helper()
	var count int
	var err error
	switch dbType {
	case "sqlite":
		err = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count)
	case "postgres":
		err = db.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = $1`, table).Scan(&count)
	case "mysql", "mariadb":
		err = db.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, table).Scan(&count)
	default:
		t.Fatalf("unsupported engine %q", dbType)
	}
	require.NoError(t, err)
	return count == 1
}

func assertCleanSchemaMigrations(t *testing.T, db *sql.DB, dbType string) {
	t.Helper()
	q := `SELECT COUNT(*) FROM schema_migrations WHERE dirty != 0`
	if dbType == "postgres" {
		q = `SELECT COUNT(*) FROM schema_migrations WHERE dirty`
	}
	var dirty int
	require.NoError(t, db.QueryRow(q).Scan(&dirty))
	assert.Equal(t, 0, dirty, "schema_migrations must have no dirty rows")
}
