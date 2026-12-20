package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func comparativeTaskNamed(t *testing.T, name string) comparativeTask {
	t.Helper()
	for _, task := range comparativeTasks() {
		if task.Name == name {
			return task
		}
	}
	t.Fatalf("no comparative task %q", name)
	return comparativeTask{}
}

// The idempotent-api prompt asks for migrations as a command, not for the
// server to create its schema when it starts, so an app that keeps the two
// apart, as tjo's convention does, must have its live checks run on a
// migrated database. The first run for #469 started it on an empty one, and
// every live check failed with "no such table" (#628).
func TestLiveChecksRunOnAMigratedDatabase(t *testing.T) {
	startupMigrate := "\tif err := migrateUp(db); err != nil {\n\t\tfmt.Fprintln(os.Stderr, err)\n\t\tos.Exit(1)\n\t}\n\n\ttype order struct"
	if !strings.Contains(compliantAPIMainSource, startupMigrate) {
		t.Fatal("the compliant API fixture no longer migrates at start the way this test expects")
	}
	migrateOnlyOnCommand := strings.Replace(compliantAPIMainSource, startupMigrate, "\ttype order struct", 1)
	dir := t.TempDir()
	writeFixtureModule(t, dir, migrateOnlyOnCommand)

	results := gradeComparativeApp(comparativeTaskNamed(t, "idempotent-api"), dir, time.Minute)
	byName := make(map[string]CheckResult, len(results))
	for _, r := range results {
		byName[r.Name] = r
	}
	for _, name := range []string{"idempotent-replay-same-key", "idempotent-conflict-different-body", "concurrent-same-key", "migrate-down-and-up"} {
		if r := byName[name]; !r.Passed {
			t.Errorf("%s on an app that migrates only on migrate up: %s", name, r.Reason)
		}
	}
}

// Every task that names a migrate command in its prompt has the harness run
// it, and no other task does: a task without one has nothing to run.
func TestOnlyTasksThatNameAMigrateCommandAreMigrated(t *testing.T) {
	for _, task := range comparativeTasks() {
		names := strings.Contains(task.Prompt, "./app migrate up")
		if task.MigrateUp != names {
			t.Errorf("%s: MigrateUp = %v, but the prompt names migrate up: %v", task.Name, task.MigrateUp, names)
		}
	}
}

// loginLimitedSource is an app that refuses a second login with 429, as an
// app that limits login attempts per address would after a few. Each check
// below logs in once, so they all pass only if each gets a server of its own.
const loginLimitedSource = `package main

import (
	"net/http"
	"os"
	"sync/atomic"
)

func main() {
	var logins atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		if logins.Add(1) > 1 {
			http.Error(w, "too many attempts", http.StatusTooManyRequests)
		}
	})
	_ = http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), mux)
}
`

func loginOnce(ctx context.Context, target *liveTarget) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/api/login", nil)
	if err != nil {
		return err
	}
	resp, err := target.Client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login returned %d", resp.StatusCode)
	}
	return nil
}

// A check must not be decided by the logins of the checks before it. In the
// first run for #469 the scratch app's login limit answered 429 to
// saas-teams/csrf-on-post's fixture login, after the checks before it had
// logged in to the same server (#628).
func TestEachLiveCheckGetsAServerOfItsOwn(t *testing.T) {
	dir := t.TempDir()
	writeFixtureModule(t, dir, loginLimitedSource)
	task := comparativeTask{Name: "login-limited", Checks: []hiddenCheck{
		{Name: "first", Run: loginOnce},
		{Name: "second", Run: loginOnce},
		{Name: "third", Run: loginOnce},
	}}

	results := gradeComparativeApp(task, dir, time.Minute)
	byName := make(map[string]CheckResult, len(results))
	for _, r := range results {
		byName[r.Name] = r
	}
	for _, ch := range task.Checks {
		if r := byName[ch.Name]; !r.Passed {
			t.Errorf("check %s: %s; want each check to log in to a server of its own", ch.Name, r.Reason)
		}
	}
}

// loginLimited answers 429 to every login after the first limit, as an app
// with a per-address login limit does to requests that all come from
// 127.0.0.1.
func loginLimited(next http.Handler, limit int) http.Handler {
	var mu sync.Mutex
	logins := 0
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/login" {
			mu.Lock()
			logins++
			over := logins > limit
			mu.Unlock()
			if over {
				http.Error(w, "too many attempts", http.StatusTooManyRequests)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// The saas-teams checks pass on a compliant app that limits logins to a few
// attempts, because each check gets a fresh server. The same app shared by
// every check fails csrf-on-post, so the limit in this test does bite.
func TestSaasChecksPassOnAnAppThatLimitsLogins(t *testing.T) {
	ctx := context.Background()
	const limit = 5
	checks := comparativeTaskNamed(t, "saas-teams").Checks

	fresh := func(ctx context.Context, _ hiddenCheck) (*liveTarget, func(), error) {
		srv := httptest.NewServer(loginLimited(newSaasTestHandler(true), limit))
		return &liveTarget{BaseURL: srv.URL, Client: srv.Client()}, srv.Close, nil
	}
	for _, r := range runLiveChecks(ctx, checks, fresh) {
		if !r.Passed {
			t.Errorf("%s on a compliant app with a login limit of %d: %s", r.Name, limit, r.Reason)
		}
	}

	shared := httptest.NewServer(loginLimited(newSaasTestHandler(true), limit))
	defer shared.Close()
	one := func(ctx context.Context, _ hiddenCheck) (*liveTarget, func(), error) {
		return &liveTarget{BaseURL: shared.URL, Client: shared.Client()}, func() {}, nil
	}
	var csrf CheckResult
	for _, r := range runLiveChecks(ctx, checks, one) {
		if r.Name == "csrf-on-post" {
			csrf = r
		}
	}
	if csrf.Passed || !strings.Contains(csrf.Reason, "429") {
		t.Fatalf("csrf-on-post on one shared server = %+v; want it refused by the login limit, or this test proves nothing", csrf)
	}
}

// A check whose server cannot be started fails with the reason, and the
// checks after it still run.
func TestALiveCheckWhoseServerFailsToStartIsReported(t *testing.T) {
	ran := 0
	checks := []hiddenCheck{
		{Name: "a", Run: func(context.Context, *liveTarget) error { ran++; return nil }},
		{Name: "b", Run: func(context.Context, *liveTarget) error { ran++; return nil }},
	}
	start := func(_ context.Context, ch hiddenCheck) (*liveTarget, func(), error) {
		if ch.Name == "a" {
			return nil, nil, errors.New("server did not become healthy")
		}
		return &liveTarget{}, func() {}, nil
	}
	results := runLiveChecks(context.Background(), checks, start)
	if len(results) != 2 || results[0].Passed || !strings.Contains(results[0].Reason, "did not become healthy") || !results[1].Passed || ran != 1 {
		t.Fatalf("results = %+v, ran = %d; want a failed with the reason and b run", results, ran)
	}
}
