package tjo

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/jobs"
)

// newDBApp builds an application on an SQLite file, configured only through
// the environment.
func newDBApp(t *testing.T, dbPath string) *Tjo {
	t.Helper()
	for k, v := range map[string]string{
		"APP_NAME": "Jobs", "DEBUG": "false", "PORT": "4000",
		"SESSION_TYPE": "cookie", "COOKIE_NAME": "tjo", "COOKIE_LIFETIME": "1440",
		"DATABASE_TYPE": "sqlite", "DATABASE_NAME": dbPath, "CACHE": "",
		"KEY": "12345678901234567890123456789012",
	} {
		t.Setenv(k, v)
	}

	dir := t.TempDir()
	g := &Tjo{}
	if err := g.New(dir); err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	return g
}

// waitFor polls cond until it holds or the deadline passes. The SQL queue
// polls once a second, so a few seconds is the honest budget.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestQueuedJobsSurviveARestart covers issue #98. New wired the in-memory
// JobManager even with a database configured, so every queued job was lost on
// restart, and SQLQueue, the queue the docs describe, was wired by nothing.
func TestQueuedJobsSurviveARestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")

	before := newDBApp(t, dbPath)
	if err := before.Background.Jobs.Enqueue(jobs.NewJob("greet", "", map[string]interface{}{"to": "world"})); err != nil {
		t.Fatal(err)
	}
	// A job some worker had claimed when the process died: running, with a
	// lock older than LockTimeout.
	if err := before.Background.Jobs.Enqueue(jobs.NewJob("greet", "", map[string]interface{}{"to": "claimed"})); err != nil {
		t.Fatal(err)
	}
	if _, err := before.Data.DB.Pool.Exec(
		`UPDATE tjo_jobs SET status = 'running', attempts = 1, locked_by = 'dead', locked_at = ? WHERE payload LIKE '%claimed%'`,
		time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	_ = before.Shutdown(context.Background())

	after := newDBApp(t, dbPath)
	defer after.Shutdown(context.Background())

	var ran atomic.Int32
	after.Background.Jobs.RegisterHandlerFunc("greet", func(ctx context.Context, job *jobs.Job) error {
		ran.Add(1)
		return nil
	})
	if err := after.Background.Jobs.Start(); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "both jobs to run after the restart", func() bool { return ran.Load() == 2 })
}

// TestWorkflowSurvivesSleepThroughBackground: a workflow parks at Sleep. On the
// in-memory queue it was lost there, with a log line pointing at SQLQueue.
func TestWorkflowSurvivesSleepThroughBackground(t *testing.T) {
	g := newDBApp(t, filepath.Join(t.TempDir(), "app.db"))
	defer g.Shutdown(context.Background())

	var second atomic.Bool
	err := g.Background.Jobs.RegisterWorkflow("onboard", func(ctx context.Context, job *jobs.Job) error {
		wf := g.Background.Workflows.For(job)
		if err := jobs.Do(ctx, wf, "first", func(context.Context) error { return nil }); err != nil {
			return err
		}
		if err := wf.Sleep(ctx, "pause", 10*time.Millisecond); err != nil {
			return err
		}
		return jobs.Do(ctx, wf, "second", func(context.Context) error {
			second.Store(true)
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := g.Background.Jobs.Start(); err != nil {
		t.Fatal(err)
	}
	if err := g.Background.Jobs.Enqueue(jobs.NewJob("onboard", "", nil)); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "the step after Sleep", second.Load)
}
