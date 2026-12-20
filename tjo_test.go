package tjo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexedwards/scs/v2"
	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/logging"
)

func TestTjo_New(t *testing.T) {
	// Create a temporary directory for testing
	tempDir, err := os.MkdirTemp("", "tjo_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	// Create required directories
	dirs := []string{"handlers", "migrations", "views", "email", "data", "public", "tmp", "logs", "middleware"}
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(tempDir, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}

	// Create a test .env file
	envContent := `
APP_NAME=TestApp
KEY=12345678901234567890123456789012
DEBUG=false
PORT=4000
SESSION_TYPE=cookie
COOKIE_DOMAIN=localhost
COOKIE_NAME=tjo
COOKIE_LIFETIME=1440
COOKIE_PERSIST=true
COOKIE_SECURE=false
DATABASE_TYPE=
DSN=
CACHE=
REDIS_HOST=
REDIS_PASSWORD=
REDIS_PREFIX=tjo
`
	envFile := filepath.Join(tempDir, ".env")
	if err := os.WriteFile(envFile, []byte(envContent), 0644); err != nil {
		t.Fatal(err)
	}

	// Test New function
	g := &Tjo{}
	err = g.New(tempDir)
	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}

	// Verify basic initialization
	if g.AppName != "TestApp" {
		t.Errorf("Expected AppName to be TestApp, got %s", g.AppName)
	}

	if g.Debug != false {
		t.Errorf("Expected Debug to be false, got %v", g.Debug)
	}

	if g.RootPath != tempDir {
		t.Errorf("Expected RootPath to be %s, got %s", tempDir, g.RootPath)
	}
}

func TestTjo_Init(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "tjo_init_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	g := &Tjo{}

	paths := initPaths{
		rootPath:    tempDir,
		folderNames: []string{"test1", "test2"},
	}

	err = g.Init(paths)
	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}

	// Check if directories were created
	for _, folder := range paths.folderNames {
		path := filepath.Join(tempDir, folder)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Errorf("Expected directory %s to exist", path)
		}
	}
}

func TestConfig_Cookie(t *testing.T) {
	c := config.CookieConfig{
		Name:     "test_cookie",
		Lifetime: 1440,
		Persist:  true,
		Secure:   false,
		Domain:   "localhost",
	}

	if c.Name != "test_cookie" {
		t.Errorf("Expected cookie name to be test_cookie, got %s", c.Name)
	}

	if c.Lifetime != 1440 {
		t.Errorf("Expected cookie lifetime to be 1440, got %d", c.Lifetime)
	}
}

func TestServer_Configuration(t *testing.T) {
	s := Server{
		ServerName: "TestServer",
		Port:       "8080",
		Secure:     false,
		URL:        "http://localhost:8080",
	}

	if s.ServerName != "TestServer" {
		t.Errorf("Expected ServerName to be TestServer, got %s", s.ServerName)
	}

	if s.Port != "8080" {
		t.Errorf("Expected Port to be 8080, got %s", s.Port)
	}

	if s.Secure != false {
		t.Errorf("Expected Secure to be false, got %v", s.Secure)
	}
}

func TestDatabaseDSN(t *testing.T) {
	g := &Tjo{}

	tests := []struct {
		name     string
		expected string
		env      map[string]string
	}{
		{
			name: "PostgreSQL DSN",
			env: map[string]string{
				"DATABASE_TYPE":     "pgx",
				"DATABASE_HOST":     "localhost",
				"DATABASE_PORT":     "5432",
				"DATABASE_USER":     "user",
				"DATABASE_PASS":     "pass",
				"DATABASE_NAME":     "testdb",
				"DATABASE_SSL_MODE": "disable",
			},
			expected: "host=localhost port=5432 user=user dbname=testdb sslmode=disable timezone=UTC connect_timeout=5 password=pass",
		},
		{
			name: "MySQL DSN",
			env: map[string]string{
				"DATABASE_TYPE": "mysql",
				"DATABASE_HOST": "localhost",
				"DATABASE_PORT": "3306",
				"DATABASE_USER": "root",
				"DATABASE_PASS": "pass",
				"DATABASE_NAME": "testdb",
			},
			expected: "root:pass@tcp(localhost:3306)/testdb?collation=utf8mb4_unicode_ci&parseTime=true&loc=UTC&timeout=5s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			t.Setenv("KEY", "12345678901234567890123456789012")

			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("Failed to load config: %v", err)
			}
			g.Config = cfg

			dsn := g.Config.Database.DSN(g.RootPath)
			if dsn != tt.expected {
				t.Errorf("Expected DSN %s, got %s", tt.expected, dsn)
			}
		})
	}
}

func TestTjo_SessionManager(t *testing.T) {
	g := &Tjo{
		HTTP: &HTTPService{
			Session: scs.New(),
		},
		Logging: &LoggingService{
			Logger: createTestLogger(),
		},
		Config: &config.Config{
			Cookie: config.CookieConfig{
				Secure: false,
				Domain: "localhost",
			},
		},
	}

	// Test SessionLoad middleware
	handler := g.SessionLoad(nil)
	if handler == nil {
		t.Error("Expected SessionLoad to return a handler")
	}

	// Test CSRF middleware
	handler = g.CSRF(nil)
	if handler == nil {
		t.Error("Expected CSRF to return a handler")
	}
}

func TestNewRegistersHealthChecks(t *testing.T) {
	// Earlier tests call godotenv.Load on .env files with DATABASE_TYPE=, which
	// leaves an empty variable in the process environment that blocks godotenv
	// from reading this test's .env.
	os.Unsetenv("DATABASE_TYPE")
	os.Unsetenv("DATABASE_NAME")
	t.Cleanup(func() {
		os.Unsetenv("DATABASE_TYPE")
		os.Unsetenv("DATABASE_NAME")
	})

	tempDir, err := os.MkdirTemp("", "tjo_health_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	for _, dir := range []string{"handlers", "migrations", "views", "email", "data", "public", "tmp", "logs", "middleware"} {
		if err := os.MkdirAll(filepath.Join(tempDir, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}

	envContent := `
APP_NAME=HealthApp
KEY=12345678901234567890123456789012
DEBUG=false
PORT=4000
SESSION_TYPE=cookie
COOKIE_NAME=tjo
COOKIE_LIFETIME=1440
DATABASE_TYPE=sqlite3
DATABASE_NAME=health_test.db
CACHE=
`
	if err := os.WriteFile(filepath.Join(tempDir, ".env"), []byte(envContent), 0644); err != nil {
		t.Fatal(err)
	}

	g := &Tjo{}
	if err := g.New(tempDir); err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if g.Data.DB.Pool == nil {
		t.Fatal("test setup is wrong: no database pool, so this proves nothing")
	}

	status := g.Logging.Health.CheckHealth()

	if _, ok := status.Checks["database"]; !ok {
		t.Errorf("no 'database' health check registered; got checks: %v", status.Checks)
	}

	if status.Version == "" {
		t.Error("health status carries no version")
	}
}

// TestNewAcceptsModules is the test whose absence let issue #6 ship: nothing in
// the repo ever passed a module to New(), so nobody noticed that no module
// could satisfy the Module interface and that the example in New's own doc
// comment did not compile.
func TestNewAcceptsModules(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "tjo_module_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	for _, dir := range []string{"handlers", "migrations", "views", "email", "data", "public", "tmp", "logs", "middleware"} {
		if err := os.MkdirAll(filepath.Join(tempDir, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}

	envContent := `
APP_NAME=ModuleApp
KEY=12345678901234567890123456789012
DEBUG=false
PORT=4000
SESSION_TYPE=cookie
COOKIE_NAME=tjo
COOKIE_LIFETIME=1440
DATABASE_TYPE=
CACHE=
`
	if err := os.WriteFile(filepath.Join(tempDir, ".env"), []byte(envContent), 0644); err != nil {
		t.Fatal(err)
	}

	mod := &testModule{name: "probe"}

	g := &Tjo{}
	if err := g.New(tempDir, mod); err != nil {
		t.Fatalf("New() with a module failed: %v", err)
	}

	if !mod.initCalled {
		t.Error("module was registered but Initialize was never called")
	}

	if g.Modules.Get("probe") == nil {
		t.Error("module is not in the registry after New()")
	}
}

// TestSchedulerActuallyRuns covers issue #11. The cron scheduler was created
// and handed a daily badger GC job, and ScheduleCron returned entry IDs for
// user jobs -- but Start() was never called, so nothing ever fired. Badger
// therefore never reclaimed value-log space and every user cron silently
// no-opped while reporting success.
func TestSchedulerActuallyRuns(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "tjo_cron_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	for _, dir := range []string{"handlers", "migrations", "views", "email", "data", "public", "tmp", "logs", "middleware"} {
		if err := os.MkdirAll(filepath.Join(tempDir, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}

	envContent := "\nAPP_NAME=CronApp\nKEY=12345678901234567890123456789012\nDEBUG=false\nPORT=4000\nSESSION_TYPE=cookie\nCOOKIE_NAME=tjo\nCOOKIE_LIFETIME=1440\nDATABASE_TYPE=\nCACHE=\n"
	if err := os.WriteFile(filepath.Join(tempDir, ".env"), []byte(envContent), 0644); err != nil {
		t.Fatal(err)
	}

	g := &Tjo{}
	if err := g.New(tempDir); err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer g.Background.Scheduler.Stop()

	fired := make(chan struct{}, 1)
	if _, err := g.Background.ScheduleCron("probe", "@every 1s", func() {
		select {
		case fired <- struct{}{}:
		default:
		}
	}); err != nil {
		t.Fatalf("ScheduleCron failed: %v", err)
	}

	select {
	case <-fired:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduled cron never fired; the scheduler was never started")
	}
}

// TestRouterHasSessionAndCSRFMiddleware guards an initialisation-order bug
// that disabled two security middlewares in every application.
//
// routes() gates SessionLoad and CSRF behind a non-nil g.HTTP.Session:
//
//	if g.HTTP != nil && g.HTTP.Session != nil {
//		mux.Use(g.SessionLoad)
//		mux.Use(g.CSRF)
//	}
//
// New() built the router before assigning g.HTTP.Session, so the condition was
// always false and neither middleware was ever installed. Nothing failed and
// nothing was logged; requests simply carried no session and no CSRF token.
//
// The observable difference is a cookie: with the middleware wired, nosurf
// sets csrf_token on the response. Without it, the router sets nothing.
func TestRouterHasSessionAndCSRFMiddleware(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "tjo_middleware_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	for _, dir := range []string{"handlers", "migrations", "views", "email", "data", "public", "tmp", "logs", "middleware"} {
		if err := os.MkdirAll(filepath.Join(tempDir, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}

	envContent := "\nAPP_NAME=MiddlewareApp\nKEY=12345678901234567890123456789012\nDEBUG=false\nPORT=4000\nSESSION_TYPE=cookie\nCOOKIE_NAME=tjo\nCOOKIE_LIFETIME=1440\nDATABASE_TYPE=\nCACHE=\n"
	if err := os.WriteFile(filepath.Join(tempDir, ".env"), []byte(envContent), 0644); err != nil {
		t.Fatal(err)
	}

	g := &Tjo{}
	if err := g.New(tempDir); err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	g.HTTP.Router.Get("/probe", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest("GET", "/probe", nil)
	w := httptest.NewRecorder()
	g.HTTP.Router.ServeHTTP(w, req)

	// Two separate assertions, because the two middlewares fail independently
	// and GHSA-9m5v-pvgv-cv8j was both of them silently absent at once.
	//
	// This used to look for a csrf_token cookie, which was nosurf's mechanism.
	// Tokens now live in the session, so there is no second cookie to find --
	// and checking the session cookie plus the token header proves more than
	// the old assertion did: one shows SessionLoad ran, the other shows CSRF
	// ran and minted a token.
	var sawSession bool
	for _, c := range w.Result().Cookies() {
		if c.Name == "tjo" {
			sawSession = true
		}
	}
	if !sawSession {
		t.Error("no session cookie: SessionLoad was not installed, so every " +
			"application runs without session loading")
	}

	if w.Header().Get("X-CSRF-Token") == "" {
		t.Error("no X-CSRF-Token header: the CSRF middleware was not installed, so " +
			"every application runs without CSRF protection and AJAX clients " +
			"have no way to obtain a token")
	}
}

// createTestLogger creates a quiet structured logger for testing.
func createTestLogger() *logging.Logger {
	return logging.New(logging.Config{
		Level:      logging.InfoLevel,
		Writer:     io.Discard,
		Service:    "test",
		EnableJSON: true,
	})
}

// An application configured with CACHE=database and no Redis starts cleanly,
// serves requests, and supports Cache, Locker and Remember on its database.
func TestNewWithDatabaseCacheRunsWithoutRedis(t *testing.T) {
	for _, k := range []string{"APP_NAME", "KEY", "DEBUG", "PORT", "COOKIE_NAME", "COOKIE_LIFETIME", "DATABASE_TYPE", "DATABASE_NAME", "CACHE", "REDIS_HOST", "SESSION_TYPE"} {
		os.Unsetenv(k)
		k := k
		t.Cleanup(func() { os.Unsetenv(k) })
	}

	tempDir := t.TempDir()
	for _, dir := range []string{"handlers", "migrations", "views", "email", "data", "public", "tmp", "logs", "middleware"} {
		if err := os.MkdirAll(filepath.Join(tempDir, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}

	envContent := `
APP_NAME=DBCacheApp
KEY=12345678901234567890123456789012
DEBUG=false
PORT=4000
SESSION_TYPE=cookie
COOKIE_NAME=tjo
COOKIE_LIFETIME=1440
DATABASE_TYPE=sqlite
DATABASE_NAME=cache_app.db
CACHE=database
REDIS_HOST=
`
	if err := os.WriteFile(filepath.Join(tempDir, ".env"), []byte(envContent), 0644); err != nil {
		t.Fatal(err)
	}

	app := &Tjo{}
	if err := app.New(tempDir); err != nil {
		t.Fatalf("New() with CACHE=database failed: %v", err)
	}
	defer func() {
		if err := app.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	if app.Data.Cache == nil {
		t.Fatal("app.Data.Cache is nil with CACHE=database")
	}
	if app.Data.redisPool != nil {
		t.Fatal("redisPool should be nil when Redis is not configured")
	}

	ctx := context.Background()
	val, err := cache.Remember(ctx, app.Data.Cache, "greeting", time.Minute, func(context.Context) (string, error) {
		return "hello-from-db-cache", nil
	})
	if err != nil || val != "hello-from-db-cache" {
		t.Fatalf("Remember = (%q, %v), want hello-from-db-cache", val, err)
	}

	locker, ok := app.Data.Cache.(cache.Locker)
	if !ok {
		t.Fatalf("app.Data.Cache (%T) does not implement cache.Locker", app.Data.Cache)
	}
	lk, err := locker.Lock(ctx, "job-lock", 5*time.Second)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if err := lk.Release(ctx); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// Serve a request through the router.
	app.HTTP.Router.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
		got, err := cache.GetTyped[string](r.Context(), app.Data.Cache, "greeting")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(got))
	})
	rec := httptest.NewRecorder()
	app.HTTP.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello-from-db-cache" {
		t.Fatalf("GET /ping = %d %q, want 200 hello-from-db-cache", rec.Code, rec.Body.String())
	}
}
