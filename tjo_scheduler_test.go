package tjo_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/ops"
	"github.com/jimmitjoo/tjo/scheduler"
)

func newDatabaseCacheApp(t *testing.T, dbPath string) *tjo.Tjo {
	t.Helper()

	root := t.TempDir()
	env := strings.Join([]string{
		"APP_NAME=schedtest",
		"DATABASE_TYPE=sqlite",
		"DATABASE_NAME=" + dbPath,
		"CACHE=database",
		"SESSION_TYPE=cookie",
		"KEY=0123456789abcdef0123456789abcdef",
	}, "\n")
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte(env), 0600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"DATABASE_TYPE", "DATABASE_NAME", "CACHE", "SESSION_TYPE", "KEY", "REDIS_HOST"} {
		prev, had := os.LookupEnv(k)
		_ = os.Unsetenv(k)
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(k, prev)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}

	app := &tjo.Tjo{}
	if err := app.New(root); err != nil {
		t.Fatalf("Tjo.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.Shutdown(ctx)
	})
	return app
}

// Two Tjo app instances sharing one database with CACHE=database wire
// app.Schedule automatically, run OnOneInstance tasks once per tick, and expose
// schedule + next run + last error on the ops dashboard through the router.
func TestTwoAppInstancesShareDistributedSchedulerAndReportToOps(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shared.db")

	appA := newDatabaseCacheApp(t, dbPath)
	appB := newDatabaseCacheApp(t, dbPath)

	var (
		runs    atomic.Int32
		perSec  = map[int64]int{}
		secMu   sync.Mutex
	)
	tickTask := func(context.Context) error {
		runs.Add(1)
		sec := time.Now().UTC().Unix()
		secMu.Lock()
		perSec[sec]++
		secMu.Unlock()
		return nil
	}

	for _, app := range []*tjo.Tjo{appA, appB} {
		if err := app.Schedule.Add("nightly-cleanup", "0 2 * * *", func(context.Context) error {
			return nil
		}, scheduler.OnOneInstance(), scheduler.WithoutOverlapping()); err != nil {
			t.Fatalf("app.Schedule.Add(nightly-cleanup): %v", err)
		}
		if err := app.Schedule.Add("heartbeat", "@every 1s", tickTask, scheduler.OnOneInstance()); err != nil {
			t.Fatalf("app.Schedule.Add(heartbeat): %v", err)
		}
	}

	appA.Schedule.Start()
	appB.Schedule.Start()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && runs.Load() < 2 {
		time.Sleep(25 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = appA.Schedule.Stop(stopCtx)
	_ = appB.Schedule.Stop(stopCtx)

	if got := runs.Load(); got < 2 {
		t.Fatalf("expected at least 2 ticks across two Tjo instances, got %d", got)
	}
	secMu.Lock()
	for sec, count := range perSec {
		if count > 1 {
			t.Errorf("second %d ran %d times across two Tjo instances, want 1", sec, count)
		}
	}
	secMu.Unlock()

	// Verify app.Background.CronStatus() converts directly into ops.CronRun
	// and renders Schedule + Next run through the admin router.
	panel := admin.New(admin.Config{
		Authorizer: admin.AllowAll,
		Title:      "Ops Test",
	})
	panel.AddPage(ops.Page(ops.Config{
		Cron: ops.CronFunc(func() []ops.CronRun {
			status := appA.Background.CronStatus()
			out := make([]ops.CronRun, 0, len(status))
			for _, r := range status {
				out = append(out, ops.CronRun(r))
			}
			return out
		}),
	}))
	if err := panel.Err(); err != nil {
		t.Fatal(err)
	}
	appA.HTTP.Router.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))

	req := httptest.NewRequest(http.MethodGet, "/admin/p/ops", nil)
	rec := httptest.NewRecorder()
	appA.HTTP.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/p/ops = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"nightly-cleanup", "0 2 * * *", "heartbeat", "@every 1s", "Next run", "Schedule"} {
		if !strings.Contains(body, want) {
			t.Errorf("/admin/p/ops lacks %q", want)
		}
	}
}
