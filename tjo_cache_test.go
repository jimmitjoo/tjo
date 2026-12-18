package tjo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/cache"
)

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
