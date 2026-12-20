package tjotest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/golang-migrate/migrate/v4"
	migratemysql "github.com/golang-migrate/migrate/v4/database/mysql"
	migratepostgres "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jimmitjoo/tjo"
)

const (
	databaseURLEnv = "TJOTEST_DATABASE_URL"

	staleDBAge       = time.Hour
	staleTemplateAge = 24 * time.Hour

	pgTemplatePrefix   = "tjotest_tpl_"
	pgBuildPrefix      = "tjotest_build_"
	testDBPrefix       = "tjotest_"
	mysqlReadyTable    = "_tjotest_ready"
	provisionTimeout   = 2 * time.Minute
	cleanupTimeout     = 15 * time.Second
	lockReleaseTimeout = 10 * time.Second
)

// WithDatabase configures tjotest.New to create an isolated per-test database
// on the PostgreSQL, MySQL, or MariaDB server named by dsn, cloned from a
// migrated template database. Passing an empty string forces the default
// SQLite database even when TJOTEST_DATABASE_URL is set (#401).
//
// Templates cover app.Migrations; tables created lazily at runtime by store
// ensureSchema helpers (jobs, cache, payments, etc.) are created per test
// database on demand.
func WithDatabase(dsn string) Option {
	return func(g *tjo.Tjo) {
		//lint:ignore SA1019 chains the lookup an earlier Option set; Getenv would call this one back.
		prev := g.Env
		tjo.WithEnv(func(key string) (string, bool) {
			if key == databaseURLEnv {
				return dsn, true
			}
			if prev != nil {
				return prev(key)
			}
			return "", false
		})(g)
	}
}

type parsedDSN struct {
	kind      string // "postgres" or "mysql"
	driver    string // "pgx" or "mysql"
	raw       string
	adminDSN  string
	serverKey string

	// pgURL is populated for PostgreSQL URLs.
	pgURL *url.URL
	// mysqlCfg is populated for MySQL / MariaDB DSNs.
	mysqlCfg *mysqldriver.Config
}

// parseDatabaseDSN parses a PostgreSQL URL (postgres:// or postgresql://) or a
// MySQL/MariaDB DSN (mysql:// URL or go-sql-driver user:pass@tcp(host:port)/db?...),
// preserving all user options (TLS, charset, clientFoundRows, etc.) and
// passwords containing @, :, or spaces (#401).
func parseDatabaseDSN(raw string) (*parsedDSN, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("tjotest: empty database DSN")
	}

	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("tjotest: parse postgres DSN: %w", err)
		}
		if u.Host == "" {
			return nil, errors.New("tjotest: postgres DSN is missing host")
		}
		// Match production DSN() defaults: force timezone=UTC when the caller
		// did not set one explicitly.
		q := u.Query()
		if !q.Has("timezone") {
			if u.RawQuery == "" {
				u.RawQuery = "timezone=UTC"
			} else {
				u.RawQuery += "&timezone=UTC"
			}
		}
		user := ""
		if u.User != nil {
			user = u.User.Username()
		}
		return &parsedDSN{
			kind:      "postgres",
			driver:    "pgx",
			raw:       raw,
			adminDSN:  u.String(),
			serverKey: "postgres|" + u.Host + "|" + user,
			pgURL:     u,
		}, nil
	}

	if strings.HasPrefix(lower, "mysql://") {
		cfg, err := parseMySQLURL(raw)
		if err != nil {
			return nil, err
		}
		return &parsedDSN{
			kind:      "mysql",
			driver:    "mysql",
			raw:       raw,
			adminDSN:  cfg.FormatDSN(),
			serverKey: "mysql|" + cfg.Addr + "|" + cfg.User,
			mysqlCfg:  cfg,
		}, nil
	}

	// go-sql-driver/mysql native DSN (e.g. root:p@ss: word@tcp(127.0.0.1:3306)/db?parseTime=true).
	cfg, err := mysqldriver.ParseDSN(raw)
	if err != nil {
		return nil, fmt.Errorf("tjotest: unsupported or malformed database DSN (expected postgres://, mysql://, or go-sql-driver MySQL DSN): %w", err)
	}
	rawQuery := ""
	if idx := strings.LastIndex(raw, "?"); idx >= 0 {
		rawQuery = raw[idx+1:]
	}
	applyMySQLDefaults(cfg, rawQuery)
	return &parsedDSN{
		kind:      "mysql",
		driver:    "mysql",
		raw:       raw,
		adminDSN:  cfg.FormatDSN(),
		serverKey: "mysql|" + cfg.Addr + "|" + cfg.User,
		mysqlCfg:  cfg,
	}, nil
}

func parseMySQLURL(raw string) (*mysqldriver.Config, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("tjotest: parse mysql URL: %w", err)
	}
	if u.Host == "" {
		return nil, errors.New("tjotest: mysql URL is missing host")
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":3306"
	}

	// Parse query parameters through go-sql-driver's own parser so tls,
	// charset, collation, parseTime, loc, clientFoundRows, and custom params
	// are preserved verbatim.
	dummy := "tcp(" + host + ")/"
	if u.RawQuery != "" {
		dummy += "?" + u.RawQuery
	}
	cfg, err := mysqldriver.ParseDSN(dummy)
	if err != nil {
		return nil, fmt.Errorf("tjotest: parse mysql URL options: %w", err)
	}
	if u.User != nil {
		cfg.User = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			cfg.Passwd = pw
		}
	}
	cfg.DBName = strings.TrimPrefix(u.Path, "/")
	applyMySQLDefaults(cfg, u.RawQuery)
	return cfg, nil
}

// applyMySQLDefaults matches production DatabaseConfig.DSN(): ensure
// parseTime=true and loc=UTC when the caller did not specify them, so scanning
// DATETIME/TIMESTAMP columns behaves identically in tests and production.
func applyMySQLDefaults(cfg *mysqldriver.Config, rawQuery string) {
	q, _ := url.ParseQuery(rawQuery)
	if !q.Has("parseTime") {
		cfg.ParseTime = true
	}
	if !q.Has("loc") {
		cfg.Loc = time.UTC
	}
}

func (p *parsedDSN) withDB(dbName string) string {
	if p.kind == "postgres" {
		cp := *p.pgURL
		cp.Path = "/" + dbName
		return cp.String()
	}
	cp := p.mysqlCfg.Clone()
	cp.DBName = dbName
	return cp.FormatDSN()
}

func (p *parsedDSN) migrateSQLDSN(dbName string) string {
	if p.kind == "postgres" {
		return p.withDB(dbName)
	}
	cp := p.mysqlCfg.Clone()
	cp.DBName = dbName
	cp.MultiStatements = true
	return cp.FormatDSN()
}

// Process-wide state for template caching and once-per-binary stale sweeping.
var (
	readyTemplates     sync.Map // key: serverKey+"|"+tplName -> struct{}
	sweptServers       sync.Map // key: serverKey -> struct{}
	templateBuildCount atomic.Int64
)

func lockKey64(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return int64(h.Sum64())
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("tjotest: crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)
}

func migrationsHash(fsys fs.FS) (hash string, hasSQL bool, err error) {
	if fsys == nil {
		return "", false, nil
	}
	var paths []string
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".sql") {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return "", false, fmt.Errorf("tjotest: walk migrations: %w", err)
	}
	if len(paths) == 0 {
		return "", false, nil
	}
	sort.Strings(paths)

	h := sha256.New()
	for _, p := range paths {
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return "", false, fmt.Errorf("tjotest: read migration %s: %w", p, err)
		}
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00", p, len(data))
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{'\x00'})
	}
	return hex.EncodeToString(h.Sum(nil))[:16], true, nil
}

func wrapCreateDBError(kind string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if kind == "postgres" {
		if strings.Contains(msg, "42501") || strings.Contains(strings.ToLower(msg), "permission denied to create database") {
			return fmt.Errorf("tjotest: PostgreSQL user lacks CREATEDB privilege required to create isolated test databases (grant CREATEDB, or omit TJOTEST_DATABASE_URL/WithDatabase to use default SQLite): %w", err)
		}
		return err
	}
	if strings.Contains(msg, "Error 1044") || strings.Contains(msg, "Error 1227") || strings.Contains(strings.ToLower(msg), "access denied") {
		return fmt.Errorf("tjotest: MySQL/MariaDB user lacks CREATE privilege required to create isolated test databases (grant CREATE, DROP on `tjotest_%%`.*, or omit TJOTEST_DATABASE_URL/WithDatabase to use default SQLite): %w", err)
	}
	return err
}

func provisionDatabase(t testing.TB, rawDSN string, migrations fs.FS) (map[string]string, bool) {
	t.Helper()

	pd, err := parseDatabaseDSN(rawDSN)
	if err != nil {
		t.Fatal(err)
	}

	hash, hasSQL, err := migrationsHash(migrations)
	if err != nil {
		t.Fatal(err)
	}
	tplName := ""
	if hasSQL {
		tplName = pgTemplatePrefix + hash
	}

	adminDB, err := sql.Open(pd.driver, pd.adminDSN)
	if err != nil {
		t.Fatalf("tjotest: open %s admin connection: %v", pd.kind, err)
	}
	// Keep admin pool small: one pinned connection for the liveness lock plus
	// at most one transient connection for template/create/drop DDL, closed in
	// t.Cleanup before adminDB is closed.
	adminDB.SetMaxOpenConns(2)
	adminDB.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = adminDB.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	defer cancel()

	// Once per test binary per server, reap stale databases left behind by
	// killed runs (skipping any database whose liveness lock is held).
	if _, already := sweptServers.LoadOrStore(pd.serverKey, struct{}{}); !already {
		sweepStaleDatabases(ctx, adminDB, pd, tplName, time.Now(), staleDBAge, staleTemplateAge)
	}

	if hasSQL {
		cacheKey := pd.serverKey + "|" + tplName
		if _, ok := readyTemplates.Load(cacheKey); !ok {
			if err := ensureTemplateDatabase(ctx, adminDB, pd, tplName, migrations); err != nil {
				t.Fatalf("tjotest: prepare template %s: %v", tplName, err)
			}
			readyTemplates.Store(cacheKey, struct{}{})
		}
	}

	dbName := fmt.Sprintf("%s%d_%s", testDBPrefix, time.Now().Unix(), randHex(4))

	// Hold a session-level liveness lock on a pinned connection for the entire
	// lifetime of this test database so no concurrent sweep can ever drop it,
	// even if the test suite runs past staleDBAge (#401).
	liveConn, releaseLive, err := acquireLivenessLock(ctx, adminDB, pd.kind, "tjotest:db:"+dbName)
	if err != nil {
		t.Fatalf("tjotest: acquire liveness lock for %s: %v", dbName, err)
	}

	if err := createAndCloneTestDB(ctx, adminDB, pd, dbName, tplName); err != nil {
		releaseLive()
		_ = liveConn.Close()
		t.Fatalf("tjotest: create test database %s: %v", dbName, err)
	}

	// Register DROP DATABASE + liveness release BEFORE app.Shutdown is
	// registered in tjotest.New. Because t.Cleanup runs LIFO, app.Shutdown
	// closes the test pool first, then we drop dbName, then release the
	// liveness lock so no sweep races with our own drop.
	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupTimeout)
		defer dropCancel()
		defer func() {
			releaseLive()
			_ = liveConn.Close()
		}()
		dropStmt := "DROP DATABASE IF EXISTS " + quoteIdent(pd.kind, dbName)
		if pd.kind == "postgres" {
			dropStmt += " WITH (FORCE)"
		}
		if _, err := adminDB.ExecContext(dropCtx, dropStmt); err != nil {
			t.Errorf("tjotest: drop test database %s: %v", dbName, err)
		}
	})

	testDSN := pd.withDB(dbName)
	settings := map[string]string{
		"DATABASE_TYPE": pd.kind,
		"TJOTEST_DSN":   testDSN,
		"DATABASE_NAME": dbName,
	}
	return settings, hasSQL
}

func quoteIdent(kind, name string) string {
	if kind == "postgres" {
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func acquireLivenessLock(ctx context.Context, adminDB *sql.DB, kind, lockName string) (*sql.Conn, func(), error) {
	conn, err := adminDB.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	if kind == "postgres" {
		key := lockKey64(lockName)
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
		return conn, func() {
			uCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), lockReleaseTimeout)
			defer cancel()
			_, _ = conn.ExecContext(uCtx, "SELECT pg_advisory_unlock($1)", key)
		}, nil
	}

	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", lockName).Scan(&got); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if !got.Valid || got.Int64 != 1 {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("GET_LOCK(%q) returned %v", lockName, got)
	}
	return conn, func() {
		uCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), lockReleaseTimeout)
		defer cancel()
		var ignored sql.NullInt64
		_ = conn.QueryRowContext(uCtx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&ignored)
	}, nil
}

func tryLivenessLock(ctx context.Context, conn *sql.Conn, kind, lockName string) (bool, func(), error) {
	if kind == "postgres" {
		key := lockKey64(lockName)
		var ok bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&ok); err != nil {
			return false, nil, err
		}
		if !ok {
			return false, nil, nil
		}
		return true, func() {
			uCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), lockReleaseTimeout)
			defer cancel()
			_, _ = conn.ExecContext(uCtx, "SELECT pg_advisory_unlock($1)", key)
		}, nil
	}
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", lockName).Scan(&got); err != nil {
		return false, nil, err
	}
	if !got.Valid || got.Int64 != 1 {
		return false, nil, nil
	}
	return true, func() {
		uCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), lockReleaseTimeout)
		defer cancel()
		var ignored sql.NullInt64
		_ = conn.QueryRowContext(uCtx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&ignored)
	}, nil
}

func withTemplateLock(ctx context.Context, adminDB *sql.DB, kind, tplName string, fn func(conn *sql.Conn) error) error {
	conn, err := adminDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	lockName := "tjotest:tpl:" + tplName
	if kind == "postgres" {
		key := lockKey64(lockName)
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
			return fmt.Errorf("pg_advisory_lock(%s): %w", lockName, err)
		}
		defer func() {
			uCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), lockReleaseTimeout)
			defer cancel()
			_, _ = conn.ExecContext(uCtx, "SELECT pg_advisory_unlock($1)", key)
		}()
		return fn(conn)
	}

	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 120)", lockName).Scan(&got); err != nil {
		return fmt.Errorf("GET_LOCK(%s): %w", lockName, err)
	}
	if !got.Valid || got.Int64 != 1 {
		return fmt.Errorf("GET_LOCK(%s) timed out or failed (got %v)", lockName, got)
	}
	defer func() {
		uCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), lockReleaseTimeout)
		defer cancel()
		var ignored sql.NullInt64
		_ = conn.QueryRowContext(uCtx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&ignored)
	}()
	return fn(conn)
}

func ensureTemplateDatabase(ctx context.Context, adminDB *sql.DB, pd *parsedDSN, tplName string, migrations fs.FS) error {
	return withTemplateLock(ctx, adminDB, pd.kind, tplName, func(conn *sql.Conn) error {
		if pd.kind == "postgres" {
			var exists bool
			if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)", tplName).Scan(&exists); err != nil {
				return err
			}
			if exists {
				_, _ = conn.ExecContext(ctx, fmt.Sprintf("COMMENT ON DATABASE %s IS 'tjotest_at=%d'", quoteIdent("postgres", tplName), time.Now().Unix()))
				return nil
			}
			staging := fmt.Sprintf("%s%d_%s", pgBuildPrefix, time.Now().Unix(), randHex(4))
			if _, err := conn.ExecContext(ctx, "CREATE DATABASE "+quoteIdent("postgres", staging)); err != nil {
				return wrapCreateDBError("postgres", err)
			}
			if err := runMigrationsOnDB(pd, staging, migrations); err != nil {
				dropCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupTimeout)
				_, _ = conn.ExecContext(dropCtx, "DROP DATABASE IF EXISTS "+quoteIdent("postgres", staging)+" WITH (FORCE)")
				cancel()
				return err
			}
			// Atomic rename ensures no concurrent process can ever observe a
			// half-migrated template database.
			if _, err := conn.ExecContext(ctx, "ALTER DATABASE "+quoteIdent("postgres", staging)+" RENAME TO "+quoteIdent("postgres", tplName)); err != nil {
				dropCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupTimeout)
				_, _ = conn.ExecContext(dropCtx, "DROP DATABASE IF EXISTS "+quoteIdent("postgres", staging)+" WITH (FORCE)")
				cancel()
				return err
			}
			_, _ = conn.ExecContext(ctx, "ALTER DATABASE "+quoteIdent("postgres", tplName)+" ALLOW_CONNECTIONS = false")
			_, _ = conn.ExecContext(ctx, fmt.Sprintf("COMMENT ON DATABASE %s IS 'tjotest_at=%d'", quoteIdent("postgres", tplName), time.Now().Unix()))
			templateBuildCount.Add(1)
			return nil
		}

		// MySQL / MariaDB: check for readiness marker table inside tplName.
		var readyCount int
		if err := conn.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
			tplName, mysqlReadyTable,
		).Scan(&readyCount); err != nil {
			return err
		}
		if readyCount > 0 {
			touchSQL := fmt.Sprintf("UPDATE %s.%s SET created_at = ?", quoteIdent("mysql", tplName), quoteIdent("mysql", mysqlReadyTable))
			_, _ = conn.ExecContext(ctx, touchSQL, time.Now().Unix())
			return nil
		}

		if _, err := conn.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoteIdent("mysql", tplName)); err != nil {
			return wrapCreateDBError("mysql", err)
		}
		if _, err := conn.ExecContext(ctx, "CREATE DATABASE "+quoteIdent("mysql", tplName)+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
			return wrapCreateDBError("mysql", err)
		}
		if err := runMigrationsOnDB(pd, tplName, migrations); err != nil {
			dropCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupTimeout)
			_, _ = conn.ExecContext(dropCtx, "DROP DATABASE IF EXISTS "+quoteIdent("mysql", tplName))
			cancel()
			return err
		}
		readyDDL := fmt.Sprintf("CREATE TABLE %s.%s (created_at BIGINT NOT NULL)", quoteIdent("mysql", tplName), quoteIdent("mysql", mysqlReadyTable))
		if _, err := conn.ExecContext(ctx, readyDDL); err != nil {
			return err
		}
		readyIns := fmt.Sprintf("INSERT INTO %s.%s (created_at) VALUES (?)", quoteIdent("mysql", tplName), quoteIdent("mysql", mysqlReadyTable))
		if _, err := conn.ExecContext(ctx, readyIns, time.Now().Unix()); err != nil {
			return err
		}
		templateBuildCount.Add(1)
		return nil
	})
}

func runMigrationsOnDB(pd *parsedDSN, dbName string, migrations fs.FS) error {
	source, err := iofs.New(migrations, ".")
	if err != nil {
		return fmt.Errorf("iofs migrations: %w", err)
	}
	if _, err := source.First(); errors.Is(err, fs.ErrNotExist) {
		return source.Close()
	}

	// Open the database directly with the application's own SQL driver so
	// golang-migrate never re-parses the DSN URL (which would QueryUnescape
	// passwords containing '+' or '%' or fail on pgx/mysql TLS options).
	db, err := sql.Open(pd.driver, pd.migrateSQLDSN(dbName))
	if err != nil {
		_ = source.Close()
		return fmt.Errorf("open migration db: %w", err)
	}
	defer db.Close()

	var m *migrate.Migrate
	if pd.kind == "postgres" {
		drv, err := migratepostgres.WithInstance(db, &migratepostgres.Config{DatabaseName: dbName})
		if err != nil {
			_ = source.Close()
			return fmt.Errorf("postgres migration driver: %w", err)
		}
		m, err = migrate.NewWithInstance("iofs", source, "postgres", drv)
		if err != nil {
			_ = drv.Close()
			_ = source.Close()
			return fmt.Errorf("open migrator: %w", err)
		}
	} else {
		drv, err := migratemysql.WithInstance(db, &migratemysql.Config{DatabaseName: dbName})
		if err != nil {
			_ = source.Close()
			return fmt.Errorf("mysql migration driver: %w", err)
		}
		m, err = migrate.NewWithInstance("iofs", source, "mysql", drv)
		if err != nil {
			_ = drv.Close()
			_ = source.Close()
			return fmt.Errorf("open migrator: %w", err)
		}
	}

	upErr := m.Up()
	srcErr, dbErr := m.Close()
	if upErr != nil && !errors.Is(upErr, migrate.ErrNoChange) {
		return fmt.Errorf("migrate up: %w", upErr)
	}
	if srcErr != nil {
		return fmt.Errorf("close migration source: %w", srcErr)
	}
	if dbErr != nil {
		return fmt.Errorf("close migration db: %w", dbErr)
	}
	return nil
}

func createAndCloneTestDB(ctx context.Context, adminDB *sql.DB, pd *parsedDSN, dbName, tplName string) error {
	if pd.kind == "postgres" {
		if tplName == "" {
			_, err := adminDB.ExecContext(ctx, "CREATE DATABASE "+quoteIdent("postgres", dbName))
			return wrapCreateDBError("postgres", err)
		}
		// Serialize CREATE DATABASE ... TEMPLATE under the template lock so
		// parallel tests/binaries never collide on SQLSTATE 55006.
		return withTemplateLock(ctx, adminDB, "postgres", tplName, func(conn *sql.Conn) error {
			stmt := "CREATE DATABASE " + quoteIdent("postgres", dbName) + " TEMPLATE " + quoteIdent("postgres", tplName)
			if pgServerVersionNum(ctx, conn) >= 150000 {
				stmt += " STRATEGY = FILE_COPY"
			}
			_, err := conn.ExecContext(ctx, stmt)
			return wrapCreateDBError("postgres", err)
		})
	}

	// MySQL / MariaDB.
	if _, err := adminDB.ExecContext(ctx, "CREATE DATABASE "+quoteIdent("mysql", dbName)+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		return wrapCreateDBError("mysql", err)
	}
	if tplName == "" {
		return nil
	}
	if err := cloneMySQLDatabase(ctx, pd, tplName, dbName); err != nil {
		dropCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupTimeout)
		_, _ = adminDB.ExecContext(dropCtx, "DROP DATABASE IF EXISTS "+quoteIdent("mysql", dbName))
		cancel()
		return err
	}
	return nil
}

func pgServerVersionNum(ctx context.Context, conn *sql.Conn) int {
	var raw string
	if err := conn.QueryRowContext(ctx, "SHOW server_version_num").Scan(&raw); err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(raw))
	return n
}

var (
	mysqlDefinerQuotedRe   = regexp.MustCompile("(?i)\\s+DEFINER\\s*=\\s*`[^`]*`@`[^`]*`")
	mysqlDefinerUnquotedRe = regexp.MustCompile(`(?i)\s+DEFINER\s*=\s*\S+@\S+`)
	mysqlSQLSecurityDefRe  = regexp.MustCompile(`(?i)\bSQL\s+SECURITY\s+DEFINER\b`)
)

// cloneMySQLDatabase clones every base table (preserving foreign keys,
// collations, indexes, and generated columns), copies non-generated row data
// (preserving schema_migrations and seeded rows), recreates views rewritten
// to target dstDB without DEFINER, and recreates triggers after rows are
// copied so triggers do not double-fire on seed data (#401).
func cloneMySQLDatabase(ctx context.Context, pd *parsedDSN, tplName, dstName string) error {
	dstDB, err := sql.Open("mysql", pd.withDB(dstName))
	if err != nil {
		return fmt.Errorf("open cloned mysql db: %w", err)
	}
	defer dstDB.Close()

	conn, err := dstDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("pin cloned mysql conn: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
		return err
	}
	defer func() {
		uCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), lockReleaseTimeout)
		defer cancel()
		_, _ = conn.ExecContext(uCtx, "SET FOREIGN_KEY_CHECKS = 1")
	}()

	// 1. Base tables (excluding _tjotest_ready).
	tables, err := listMySQLSchemaObjects(ctx, conn, tplName, "BASE TABLE")
	if err != nil {
		return err
	}
	for _, tbl := range tables {
		if tbl == mysqlReadyTable {
			continue
		}
		ddl, err := showCreateObject(ctx, conn, "TABLE", tplName, tbl)
		if err != nil {
			return fmt.Errorf("SHOW CREATE TABLE %s.%s: %w", tplName, tbl, err)
		}
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("create cloned table %s.%s: %w", dstName, tbl, err)
		}
	}

	// 2. Copy rows using explicit non-generated columns so GENERATED columns
	// (VIRTUAL or STORED) are computed by the engine instead of failing INSERT.
	for _, tbl := range tables {
		if tbl == mysqlReadyTable {
			continue
		}
		cols, err := listMySQLNonGeneratedColumns(ctx, conn, tplName, tbl)
		if err != nil {
			return fmt.Errorf("list columns of %s.%s: %w", tplName, tbl, err)
		}
		if len(cols) == 0 {
			continue
		}
		quotedCols := make([]string, len(cols))
		for i, c := range cols {
			quotedCols[i] = quoteIdent("mysql", c)
		}
		colList := strings.Join(quotedCols, ", ")
		copySQL := fmt.Sprintf("INSERT INTO %s.%s (%s) SELECT %s FROM %s.%s",
			quoteIdent("mysql", dstName), quoteIdent("mysql", tbl), colList,
			colList,
			quoteIdent("mysql", tplName), quoteIdent("mysql", tbl),
		)
		if _, err := conn.ExecContext(ctx, copySQL); err != nil {
			return fmt.Errorf("copy rows into %s.%s: %w", dstName, tbl, err)
		}
	}

	// 3. Views: strip DEFINER, use SQL SECURITY INVOKER, and rewrite template
	// schema qualifiers to dstName so the view reads from the test database.
	views, err := listMySQLSchemaObjects(ctx, conn, tplName, "VIEW")
	if err != nil {
		return err
	}
	if len(views) > 0 {
		remaining := make([]string, len(views))
		copy(remaining, views)
		for pass := 0; pass < len(views) && len(remaining) > 0; pass++ {
			var next []string
			var lastErr error
			for _, v := range remaining {
				ddl, err := showCreateObject(ctx, conn, "VIEW", tplName, v)
				if err != nil {
					return fmt.Errorf("SHOW CREATE VIEW %s.%s: %w", tplName, v, err)
				}
				rewritten := rewriteMySQLViewDDL(ddl, tplName, dstName)
				if _, err := conn.ExecContext(ctx, rewritten); err != nil {
					lastErr = fmt.Errorf("create cloned view %s.%s: %w", dstName, v, err)
					next = append(next, v)
				}
			}
			if len(next) == len(remaining) && lastErr != nil {
				return lastErr
			}
			remaining = next
		}
	}

	// 4. Triggers: recreated AFTER row copy so they do not double-fire on
	// migration-seeded rows.
	if err := cloneMySQLTriggers(ctx, conn, tplName, dstName); err != nil {
		return err
	}

	return nil
}

func listMySQLSchemaObjects(ctx context.Context, conn *sql.Conn, schema, tableType string) ([]string, error) {
	rows, err := conn.QueryContext(ctx,
		"SELECT table_name FROM information_schema.tables WHERE table_schema = ? AND table_type = ? ORDER BY table_name",
		schema, tableType,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func listMySQLNonGeneratedColumns(ctx context.Context, conn *sql.Conn, schema, table string) ([]string, error) {
	rows, err := conn.QueryContext(ctx,
		`SELECT column_name
		 FROM information_schema.columns
		 WHERE table_schema = ? AND table_name = ?
		   AND extra NOT LIKE '%GENERATED%'
		   AND (generation_expression IS NULL OR generation_expression = '')
		 ORDER BY ordinal_position`,
		schema, table,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

func showCreateObject(ctx context.Context, conn *sql.Conn, kind, schema, name string) (string, error) {
	query := fmt.Sprintf("SHOW CREATE %s %s.%s", kind, quoteIdent("mysql", schema), quoteIdent("mysql", name))
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	if len(cols) < 2 {
		return "", fmt.Errorf("SHOW CREATE %s returned %d columns", kind, len(cols))
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("SHOW CREATE %s returned no rows", kind)
	}
	vals := make([]sql.RawBytes, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return "", err
	}
	return string(vals[1]), rows.Err()
}

func rewriteMySQLViewDDL(ddl, tplName, dstName string) string {
	out := mysqlDefinerQuotedRe.ReplaceAllString(ddl, "")
	out = mysqlDefinerUnquotedRe.ReplaceAllString(out, "")
	out = mysqlSQLSecurityDefRe.ReplaceAllString(out, "SQL SECURITY INVOKER")
	out = strings.ReplaceAll(out, quoteIdent("mysql", tplName)+".", quoteIdent("mysql", dstName)+".")
	out = strings.ReplaceAll(out, tplName+".", dstName+".")
	return out
}

func cloneMySQLTriggers(ctx context.Context, conn *sql.Conn, tplName, dstName string) error {
	rows, err := conn.QueryContext(ctx,
		`SELECT trigger_name, event_manipulation, event_object_table, action_timing, action_statement
		 FROM information_schema.triggers
		 WHERE trigger_schema = ?
		 ORDER BY event_object_table, action_timing, event_manipulation, action_order`,
		tplName,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	type trig struct {
		name, event, table, timing, stmt string
	}
	var triggers []trig
	for rows.Next() {
		var tr trig
		if err := rows.Scan(&tr.name, &tr.event, &tr.table, &tr.timing, &tr.stmt); err != nil {
			return err
		}
		triggers = append(triggers, tr)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, tr := range triggers {
		stmt := strings.ReplaceAll(tr.stmt, quoteIdent("mysql", tplName)+".", quoteIdent("mysql", dstName)+".")
		stmt = strings.ReplaceAll(stmt, tplName+".", dstName+".")
		ddl := fmt.Sprintf("CREATE TRIGGER %s %s %s ON %s FOR EACH ROW %s",
			quoteIdent("mysql", tr.name),
			tr.timing,
			tr.event,
			quoteIdent("mysql", tr.table),
			stmt,
		)
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("create cloned trigger %s.%s: %w", dstName, tr.name, err)
		}
	}
	return nil
}

// sweepStaleDatabases removes orphaned per-test, staging, and old template
// databases left behind by killed runs. It NEVER drops a database whose
// liveness lock is held (nor does it ever use WITH (FORCE) on PostgreSQL), so
// long-running test suites are never interrupted (#401).
func sweepStaleDatabases(ctx context.Context, adminDB *sql.DB, pd *parsedDSN, keepTemplate string, now time.Time, dbMaxAge, tplMaxAge time.Duration) {
	conn, err := adminDB.Conn(ctx)
	if err != nil {
		return
	}
	defer conn.Close()

	if pd.kind == "postgres" {
		sweepPostgresDatabases(ctx, conn, keepTemplate, now, dbMaxAge, tplMaxAge)
		return
	}
	sweepMySQLDatabases(ctx, conn, keepTemplate, now, dbMaxAge, tplMaxAge)
}

func sweepPostgresDatabases(ctx context.Context, conn *sql.Conn, keepTemplate string, now time.Time, dbMaxAge, tplMaxAge time.Duration) {
	rows, err := conn.QueryContext(ctx,
		`SELECT d.datname, COALESCE(shobj_description(d.oid, 'pg_database'), '')
		 FROM pg_database d
		 WHERE d.datname LIKE 'tjotest!_%' ESCAPE '!'`,
	)
	if err != nil {
		return
	}
	type candidate struct {
		name string
		desc string
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.name, &c.desc); err != nil {
			_ = rows.Close()
			return
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return
	}
	_ = rows.Close()

	for _, c := range cands {
		if c.name == keepTemplate {
			continue
		}
		if strings.HasPrefix(c.name, pgTemplatePrefix) {
			created, ok := parseCommentTimestamp(c.desc)
			if !ok || now.Sub(created) < tplMaxAge {
				continue
			}
			locked, unlock, err := tryLivenessLock(ctx, conn, "postgres", "tjotest:tpl:"+c.name)
			if err != nil || !locked {
				continue
			}
			// Never use WITH (FORCE) in the sweep: if any connection is still
			// active, DROP DATABASE fails harmlessly instead of killing it.
			_, _ = conn.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoteIdent("postgres", c.name))
			unlock()
			continue
		}

		created, ok := parseTimestampFromDBName(c.name)
		if !ok || now.Sub(created) < dbMaxAge {
			continue
		}
		locked, unlock, err := tryLivenessLock(ctx, conn, "postgres", "tjotest:db:"+c.name)
		if err != nil || !locked {
			continue
		}
		_, _ = conn.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoteIdent("postgres", c.name))
		unlock()
	}
}

func sweepMySQLDatabases(ctx context.Context, conn *sql.Conn, keepTemplate string, now time.Time, dbMaxAge, tplMaxAge time.Duration) {
	rows, err := conn.QueryContext(ctx,
		`SELECT schema_name FROM information_schema.schemata WHERE schema_name LIKE 'tjotest!_%' ESCAPE '!'`,
	)
	if err != nil {
		return
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return
	}
	_ = rows.Close()

	for _, name := range names {
		if name == keepTemplate {
			continue
		}
		if strings.HasPrefix(name, pgTemplatePrefix) {
			locked, unlock, err := tryLivenessLock(ctx, conn, "mysql", "tjotest:tpl:"+name)
			if err != nil || !locked {
				continue
			}
			var readyCount int
			if err := conn.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
				name, mysqlReadyTable,
			).Scan(&readyCount); err == nil {
				if readyCount == 0 {
					// Abandoned partial build with no builder holding the lock.
					_, _ = conn.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoteIdent("mysql", name))
				} else {
					var createdUnix int64
					q := fmt.Sprintf("SELECT created_at FROM %s.%s LIMIT 1", quoteIdent("mysql", name), quoteIdent("mysql", mysqlReadyTable))
					if err := conn.QueryRowContext(ctx, q).Scan(&createdUnix); err == nil {
						if now.Sub(time.Unix(createdUnix, 0)) >= tplMaxAge {
							_, _ = conn.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoteIdent("mysql", name))
						}
					}
				}
			}
			unlock()
			continue
		}

		created, ok := parseTimestampFromDBName(name)
		if !ok || now.Sub(created) < dbMaxAge {
			continue
		}
		locked, unlock, err := tryLivenessLock(ctx, conn, "mysql", "tjotest:db:"+name)
		if err != nil || !locked {
			continue
		}
		_, _ = conn.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoteIdent("mysql", name))
		unlock()
	}
}

func parseTimestampFromDBName(name string) (time.Time, bool) {
	rest := ""
	switch {
	case strings.HasPrefix(name, pgBuildPrefix):
		rest = strings.TrimPrefix(name, pgBuildPrefix)
	case strings.HasPrefix(name, pgTemplatePrefix):
		return time.Time{}, false
	case strings.HasPrefix(name, testDBPrefix):
		rest = strings.TrimPrefix(name, testDBPrefix)
	default:
		return time.Time{}, false
	}
	tsStr, _, ok := strings.Cut(rest, "_")
	if !ok || tsStr == "" {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

func parseCommentTimestamp(desc string) (time.Time, bool) {
	if rest, ok := strings.CutPrefix(strings.TrimSpace(desc), "tjotest_at="); ok {
		sec, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
		if err == nil && sec > 0 {
			return time.Unix(sec, 0), true
		}
	}
	return time.Time{}, false
}
