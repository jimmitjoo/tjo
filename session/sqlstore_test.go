package session

import (
	"bytes"
	"database/sql"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// TestInitSessionSQLStoresStopCleanly guards issue #124: scs's mysqlstore and
// postgresstore start a cleanup goroutine whose StopCleanup races with the
// goroutine's own channel initialisation, so Shutdown left one goroutine behind
// per application.
func TestInitSessionSQLStoresStopCleanly(t *testing.T) {
	const (
		scsMySQLSweep    = "mysqlstore.(*MySQLStore).startCleanup"
		scsPostgresSweep = "postgresstore.(*PostgresStore).startCleanup"
		tjoSQLSweep      = "session.(*sqlStore).sweep"
	)

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	kinds := []struct {
		name        string
		sessionType string
		dbType      string
	}{
		{name: "mysql", sessionType: "database", dbType: "mysql"},
		{name: "mariadb", sessionType: "database", dbType: "mariadb"},
		{name: "postgres", sessionType: "database", dbType: "postgres"},
	}

	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			beforeMySQL := goroutinesIn(t, scsMySQLSweep)
			beforePG := goroutinesIn(t, scsPostgresSweep)
			beforeTjo := goroutinesIn(t, tjoSQLSweep)

			s := &Session{
				CookieLifetime: "60",
				CookieName:     "tjo",
				SessionType:    kind.sessionType,
				DBType:         kind.dbType,
				DBPool:         db,
			}

			mgr, err := s.InitSession()
			if err != nil {
				t.Fatalf("InitSession: %v", err)
			}

			if got := goroutinesIn(t, scsMySQLSweep); got != beforeMySQL {
				t.Errorf("started %d unstoppable scs mysqlstore cleanup goroutine(s)", got-beforeMySQL)
			}
			if got := goroutinesIn(t, scsPostgresSweep); got != beforePG {
				t.Errorf("started %d unstoppable scs postgresstore cleanup goroutine(s)", got-beforePG)
			}
			if got := goroutinesIn(t, tjoSQLSweep); got != beforeTjo+1 {
				t.Errorf("%d stoppable SQL sweeps running, want %d", got, beforeTjo+1)
			}

			Stop(mgr)
			Stop(mgr) // Idempotent: second call must not block or panic.

			if got := goroutinesIn(t, tjoSQLSweep); got != beforeTjo {
				t.Errorf("%d SQL sweeps still running after Stop, want %d", got, beforeTjo)
			}
		})
	}
}

// TestSQLStoreSweepDeletesExpiredAndStops verifies the periodic sweep actually
// deletes expired session rows, keeps live rows, and exits cleanly on StopCleanup.
func TestSQLStoreSweepDeletesExpiredAndStops(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	_, err = db.Exec(`CREATE TABLE sessions (
		token TEXT PRIMARY KEY,
		data BLOB NOT NULL,
		expiry DATETIME NOT NULL
	)`)
	if err != nil {
		t.Fatal(err)
	}

	_, err = db.Exec(`INSERT INTO sessions (token, data, expiry) VALUES
		('live', X'61', datetime('now', '+1 hour')),
		('expired', X'62', datetime('now', '-1 hour'))`)
	if err != nil {
		t.Fatal(err)
	}

	store := newSQLStore(nil, db, "DELETE FROM sessions WHERE expiry < datetime('now')", 5*time.Millisecond)
	defer store.StopCleanup()

	deadline := time.Now().Add(2 * time.Second)
	for {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected expired row to be swept, still have %d rows", count)
		}
		time.Sleep(5 * time.Millisecond)
	}

	var token string
	if err := db.QueryRow("SELECT token FROM sessions").Scan(&token); err != nil {
		t.Fatal(err)
	}
	if token != "live" {
		t.Errorf("remaining token = %q, want live", token)
	}

	store.StopCleanup()
	if got := goroutinesIn(t, "session.(*sqlStore).sweep"); got != 0 {
		t.Errorf("expected 0 sqlStore sweeps after StopCleanup, got %d", got)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestSQLStoreSweepLogsError verifies that sweep errors are reported via slog
// rather than dropped silently, so a broken schema or missing grant is visible.
func TestSQLStoreSweepLogsError(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	store := newSQLStore(nil, db, "DELETE FROM missing_sessions_table", 5*time.Millisecond)
	defer store.StopCleanup()

	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "session: could not delete expired sessions") {
		if time.Now().After(deadline) {
			t.Fatalf("expected sweep failure to be logged via slog.Warn, got %q", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("expected WARN level, got %q", logs.String())
	}
}

// TestSQLStoreIntegration exercises Commit, Find, Delete, All, expired cleanup,
// and Stop against real PostgreSQL and MySQL instances when their test DSNs are
// configured (as in CI).
func TestSQLStoreIntegration(t *testing.T) {
	cases := []struct {
		name   string
		envVar string
		driver string
		dbType string
		ddl    string
	}{
		{
			name:   "postgres",
			envVar: "TJO_TEST_POSTGRES_DSN",
			driver: "pgx",
			dbType: "postgres",
			ddl: `CREATE TABLE IF NOT EXISTS sessions (
				token TEXT PRIMARY KEY,
				data BYTEA NOT NULL,
				expiry TIMESTAMPTZ NOT NULL
			)`,
		},
		{
			name:   "mysql",
			envVar: "TJO_TEST_MYSQL_DSN",
			driver: "mysql",
			dbType: "mysql",
			ddl: `CREATE TABLE IF NOT EXISTS sessions (
				token CHAR(43) PRIMARY KEY,
				data BLOB NOT NULL,
				expiry TIMESTAMP(6) NOT NULL
			)`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.envVar)
			if dsn == "" {
				t.Skipf("%s is not set", tc.envVar)
			}

			db, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			if _, err := db.Exec(tc.ddl); err != nil {
				t.Fatalf("create sessions table: %v", err)
			}
			t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS sessions") })
			if _, err := db.Exec("DELETE FROM sessions"); err != nil {
				t.Fatalf("clean sessions table: %v", err)
			}

			s := &Session{
				CookieLifetime: "60",
				CookieName:     "tjo",
				SessionType:    "database",
				DBType:         tc.dbType,
				DBPool:         db,
			}
			mgr, err := s.InitSession()
			if err != nil {
				t.Fatalf("InitSession: %v", err)
			}
			defer Stop(mgr)

			if err := mgr.Store.Commit("live-tok", []byte("payload"), time.Now().Add(time.Hour)); err != nil {
				t.Fatalf("Commit live: %v", err)
			}
			if err := mgr.Store.Commit("stale-tok", []byte("old"), time.Now().Add(-time.Minute)); err != nil {
				t.Fatalf("Commit stale: %v", err)
			}

			data, found, err := mgr.Store.Find("live-tok")
			if err != nil || !found || string(data) != "payload" {
				t.Fatalf("Find(live-tok) = (%q, %v, %v), want (payload, true, nil)", data, found, err)
			}
			if _, found, err := mgr.Store.Find("stale-tok"); err != nil || found {
				t.Fatalf("Find(stale-tok) = (found=%v, err=%v), want (false, nil)", found, err)
			}

			// Trigger the cleanup query directly so we do not wait 5 minutes.
			store, ok := mgr.Store.(*sqlStore)
			if !ok {
				t.Fatalf("store has type %T, want *sqlStore", mgr.Store)
			}
			if _, err := db.Exec(store.deleteSQL); err != nil {
				t.Fatalf("delete expired sessions: %v", err)
			}

			var count int
			if err := db.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&count); err != nil {
				t.Fatalf("count sessions: %v", err)
			}
			if count != 1 {
				t.Errorf("remaining sessions = %d, want 1 (live-tok only)", count)
			}

			if err := mgr.Store.Delete("live-tok"); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, found, err := mgr.Store.Find("live-tok"); err != nil || found {
				t.Errorf("Find after Delete = (found=%v, err=%v), want (false, nil)", found, err)
			}
		})
	}
}
