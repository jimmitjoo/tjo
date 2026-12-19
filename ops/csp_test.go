package ops

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/internal/csphtml"
	"github.com/jimmitjoo/tjo/jobs"
)

// The dashboard is a page in the admin panel, under the same production CSP
// (script-src 'self'; style-src 'self'): an inline style is dropped, and an
// inline handler does not run, so discard went without its confirmation
// (#253).
func TestTemplatesPassProductionCSP(t *testing.T) {
	err := fs.WalkDir(templateFiles, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(templateFiles, path)
		if err != nil {
			return err
		}
		for _, v := range csphtml.Check(string(raw)) {
			t.Errorf("%s violates production CSP: %s", path, v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The rendered dashboard, with every panel that has markup of its own
// showing, and the profiler's index: nothing the policy blocks, and discard
// asks first through the panel script's data-confirm.
func TestRenderedPagesPassProductionCSP(t *testing.T) {
	db := testDB(t)
	queue := testQueue(t, db)
	ctx := context.Background()

	job := jobs.NewJob("boom", "default", nil)
	job.MaxAttempts = 1
	if err := queue.Push(job); err != nil {
		t.Fatal(err)
	}
	claimed, err := queue.TryPop(ctx, "w")
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Fail(ctx, claimed, errors.New("boom")); err != nil {
		t.Fatal(err)
	}

	recorder := NewRecorder(0)
	panel := admin.New(admin.Config{Authorizer: allowProfiling{}, Title: "Ops Test"})
	panel.AddPage(Pages(Config{
		Recorder: recorder,
		Queues:   []*jobs.SQLQueue{queue},
		Profiler: true,
		Cron: CronFunc(func() []CronRun {
			return []CronRun{{Name: "nightly", Schedule: "0 3 * * *", LastRun: time.Now(), Runs: 1}}
		}),
	})...)
	mux := http.NewServeMux()
	mux.Handle("/admin/", http.StripPrefix("/admin", panel.Handler("/admin")))

	body := get(t, mux, "/admin/p/ops").Body.String()
	for _, v := range csphtml.Check(body) {
		t.Errorf("the dashboard violates production CSP: %s", v)
	}
	for _, want := range []string{
		`<script src="/admin/_static/panel.js?v=`,
		`<link rel="stylesheet" href="/admin/_static/panel.css?v=`,
		"nightly",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the dashboard does not contain %s", want)
		}
	}

	forms := regexp.MustCompile(`(?is)<form method="POST".*?</form>`).FindAllString(body, -1)
	if len(forms) != 2 {
		t.Fatalf("%d POST forms rendered, want 2 (retry and discard)", len(forms))
	}
	if strings.Contains(forms[0], "data-confirm") {
		t.Error("retry asks for confirmation; it destroys nothing")
	}
	if !strings.Contains(forms[1], `data-confirm="Discard this job? It will not run again."`) {
		t.Errorf("discard does not ask first:\n%s", forms[1])
	}

	index := get(t, mux, "/admin/p/pprof/")
	if index.Code != http.StatusOK {
		t.Fatalf("the profiler index: %d", index.Code)
	}
	for _, v := range csphtml.Check(index.Body.String()) {
		t.Errorf("the profiler index violates production CSP: %s", v)
	}
	// Relative, as its other links are, and resolving to the panel's
	// stylesheet wherever the panel is mounted.
	if !strings.Contains(index.Body.String(), `<link rel="stylesheet" href="../../_static/panel.css">`) {
		t.Error("the profiler index does not link the panel's stylesheet")
	}
	if css := get(t, mux, "/admin/_static/panel.css"); css.Code != http.StatusOK {
		t.Errorf("the stylesheet the index links resolves to /admin/_static/panel.css, which answers %d", css.Code)
	}
}

// allowProfiling grants everything, profiles included.
type allowProfiling struct{}

func (allowProfiling) Allow(admin.Context, admin.Query) error { return nil }
