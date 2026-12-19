package ops

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/httpclient"
	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/webhook"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/text/language"
	_ "modernc.org/sqlite"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func testQueue(t *testing.T, db *sql.DB) *jobs.SQLQueue {
	t.Helper()

	q := jobs.NewSQLQueue(db, "default", jobs.DialectSQLite)
	if err := q.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return q
}

// mount puts the dashboard behind an admin panel, which is how it is used.
func mount(t *testing.T, cfg Config, authorizer admin.Authorizer) http.Handler {
	t.Helper()

	panel := admin.New(admin.Config{Authorizer: authorizer, Title: "Ops Test"})
	panel.AddPage(Page(cfg))
	if err := panel.Err(); err != nil {
		t.Fatal(err)
	}
	return panel.Handler("/_admin")
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

// The one hard requirement: the dashboard is not reachable without the role.
//
// A page listing slow queries and error messages is a description of the
// application's internals; served to anyone who finds the URL, it is
// reconnaissance rather than operations.
func TestTheDashboardIsNotReachableWithoutTheRole(t *testing.T) {
	db := testDB(t)
	cfg := Config{Queues: []*jobs.SQLQueue{testQueue(t, db)}}

	anonymous := mount(t, cfg, admin.DenyAll)
	if code := get(t, anonymous, "/p/ops").Code; code != http.StatusNotFound {
		t.Errorf("anonymous: %d, want 404 -- the endpoint's existence was confirmed", code)
	}

	// A known account without the permission is told no, rather than told
	// nothing: it already knows the page is there.
	known := mount(t, cfg, admin.AuthorizerFunc(func(admin.Context, admin.Query) error {
		return admin.ErrForbidden
	}))
	if code := get(t, known, "/p/ops").Code; code != http.StatusForbidden {
		t.Errorf("known account without the role: %d, want 403", code)
	}

	permitted := mount(t, cfg, admin.AllowAll)
	if code := get(t, permitted, "/p/ops").Code; code != http.StatusOK {
		t.Errorf("permitted: %d, want 200", code)
	}
}

// Reading the dashboard and pressing its buttons are different permissions.
func TestRetryingAJobNeedsMoreThanReading(t *testing.T) {
	db := testDB(t)
	queue := testQueue(t, db)

	job := jobs.NewJob("send-email", "default", nil)
	job.MaxAttempts = 1
	if err := queue.Push(job); err != nil {
		t.Fatal(err)
	}
	claimed, err := queue.TryPop(context.Background(), "w")
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Fail(context.Background(), claimed, errors.New("mail server refused")); err != nil {
		t.Fatal(err)
	}

	readOnly := admin.AuthorizerFunc(func(ctx admin.Context, q admin.Query) error {
		if q.Action == admin.ActionList {
			return nil
		}
		return admin.ErrForbidden
	})

	h := mount(t, Config{Queues: []*jobs.SQLQueue{queue}}, readOnly)

	// The failed job is visible.
	body := get(t, h, "/p/ops").Body.String()
	if !strings.Contains(body, "mail server refused") {
		t.Fatalf("the failed job is not shown:\n%s", body)
	}

	refused := post(t, h, "/p/ops", url.Values{"queue": {"default"}, "job": {job.ID}, "action": {"retry"}})
	if refused.Code != http.StatusForbidden {
		t.Fatalf("retry with read-only permission: %d, want 403", refused.Code)
	}
	if queue.CountByStatus(jobs.JobStatusFailed) != 1 {
		t.Fatal("the refused retry ran anyway")
	}
}

func post(t *testing.T, h http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()

	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestRetryAndDiscard(t *testing.T) {
	db := testDB(t)
	queue := testQueue(t, db)
	ctx := context.Background()

	fail := func(jobType string) *jobs.Job {
		job := jobs.NewJob(jobType, "default", nil)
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
		return job
	}

	retried := fail("retry-me")
	discarded := fail("discard-me")

	h := mount(t, Config{Queues: []*jobs.SQLQueue{queue}}, admin.AllowAll)

	if code := post(t, h, "/p/ops", url.Values{
		"queue": {"default"}, "job": {retried.ID}, "action": {"retry"},
	}).Code; code != http.StatusSeeOther {
		t.Fatalf("retry: %d", code)
	}

	if code := post(t, h, "/p/ops", url.Values{
		"queue": {"default"}, "job": {discarded.ID}, "action": {"discard"},
	}).Code; code != http.StatusSeeOther {
		t.Fatalf("discard: %d", code)
	}

	if got := queue.CountByStatus(jobs.JobStatusPending); got != 1 {
		t.Fatalf("%d pending jobs after a retry, want 1", got)
	}
	if got := queue.CountByStatus(jobs.JobStatusFailed); got != 0 {
		t.Fatalf("%d failed jobs after retrying one and discarding the other, want 0", got)
	}

	// The retried job is due now, and has its attempts back.
	claimed, err := queue.TryPop(ctx, "w")
	if err != nil {
		t.Fatalf("the retried job is not claimable: %v", err)
	}
	if claimed.ID != retried.ID {
		t.Fatalf("claimed %s, want the retried job", claimed.ID)
	}
}

// A job id from one queue must not reach into another.
func TestAnActionCannotCrossQueues(t *testing.T) {
	db := testDB(t)
	queue := testQueue(t, db)

	h := mount(t, Config{Queues: []*jobs.SQLQueue{queue}}, admin.AllowAll)

	out := post(t, h, "/p/ops", url.Values{
		"queue": {"some-other-queue"}, "job": {"1"}, "action": {"retry"},
	})
	if out.Code == http.StatusSeeOther {
		t.Fatal("an action against an unconfigured queue was accepted")
	}
}

// Errors are grouped and counted, not listed. Five hundred identical timeouts
// are one line with a number on it.
func TestErrorsAreGrouped(t *testing.T) {
	recorder := NewRecorder(100)

	for range 5 {
		recorder.OnEnd(fakeSpan{
			name:    "GET /checkout",
			kind:    trace.SpanKindServer,
			dur:     20 * time.Millisecond,
			failed:  true,
			message: "upstream timeout",
		})
	}
	recorder.OnEnd(fakeSpan{name: "GET /health", kind: trace.SpanKindServer, dur: time.Millisecond})

	groups := recorder.Errors(10)
	if len(groups) != 1 {
		t.Fatalf("%d groups, want 1: %+v", len(groups), groups)
	}
	if groups[0].Count != 5 {
		t.Fatalf("count = %d, want 5", groups[0].Count)
	}
	if groups[0].Message != "upstream timeout" {
		t.Fatalf("message = %q", groups[0].Message)
	}
}

// The buffer is bounded. A dashboard that can exhaust the process it reports on
// is worse than no dashboard.
func TestTheRecorderIsBounded(t *testing.T) {
	recorder := NewRecorder(10)

	for i := range 1000 {
		recorder.OnEnd(fakeSpan{name: "span", kind: trace.SpanKindServer, dur: time.Duration(i) * time.Millisecond})
	}

	held, capacity := recorder.Count()
	if held != 10 || capacity != 10 {
		t.Fatalf("held %d of %d, want 10 of 10", held, capacity)
	}

	// And it kept the most recent, not the first ten.
	slow := recorder.SlowRequests(1)
	if len(slow) != 1 || slow[0].Duration != 999*time.Millisecond {
		t.Fatalf("slowest = %v, want the most recent span", slow)
	}
}

// An empty panel means one of two very different things, and the page says
// which. This is what "degrade honestly" means on SQLite, where a driver that
// is not wrapped produces no query spans at all.
func TestAnEmptyQueryPanelSaysWhy(t *testing.T) {
	recorder := NewRecorder(10)
	recorder.OnEnd(fakeSpan{name: "GET /", kind: trace.SpanKindServer, dur: time.Millisecond})

	h := mount(t, Config{Recorder: recorder}, admin.AllowAll)
	body := get(t, h, "/p/ops").Body.String()

	if !strings.Contains(body, "otel.WrapDB") {
		t.Fatalf("the empty query panel does not say why it is empty:\n%s", body)
	}
	if !strings.Contains(body, "last 1 of 10 spans") {
		t.Fatal("the page does not say how big the window is")
	}
}

func TestEveryPanelSaysWhenItIsNotConfigured(t *testing.T) {
	h := mount(t, Config{}, admin.AllowAll)
	body := get(t, h, "/p/ops").Body.String()

	for _, want := range []string{
		"No recorder is configured",
		"No queues are configured",
		"No scheduler is configured",
		"No health checker is configured",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not say %q", want)
		}
	}
}

func TestCronStatusIsShown(t *testing.T) {
	next := time.Now().Add(4 * time.Hour)
	cron := CronFunc(func() []CronRun {
		return []CronRun{
			{Name: "nightly-report", Schedule: "0 2 * * *", LastRun: time.Now().Add(-2 * time.Hour), NextRun: next, Duration: 1500 * time.Millisecond, Runs: 12},
			{Name: "prune-tokens", Schedule: "@hourly", NextRun: next, Runs: 0, Failures: 1, LastError: "connection refused"},
		}
	})

	h := mount(t, Config{Cron: cron}, admin.AllowAll)
	body := get(t, h, "/p/ops").Body.String()

	for _, want := range []string{"nightly-report", "prune-tokens", "0 2 * * *", "@hourly", "Next run", "Schedule", "connection refused", "never"} {
		if !strings.Contains(body, want) {
			t.Errorf("ops page lacks %q", want)
		}
	}
}

func TestBatchesAreShownInOpsDashboard(t *testing.T) {
	db := testDB(t)
	queue := testQueue(t, db)
	batches := jobs.NewBatches(db, jobs.DialectSQLite, queue)
	if err := batches.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, err := batches.New("export-500-orders").
		Add(jobs.NewJob("export", "default", nil), jobs.NewJob("export", "default", nil)).
		Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Complete one of the two jobs so progress reads 1 / 2 (50%).
	j, err := queue.TryPop(context.Background(), "w1")
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Complete(context.Background(), j); err != nil {
		t.Fatal(err)
	}

	h := mount(t, Config{Queues: []*jobs.SQLQueue{queue}, Batches: batches}, admin.AllowAll)
	body := get(t, h, "/p/ops").Body.String()

	for _, want := range []string{"Job batches", "export-500-orders", "running", "1 / 2 (50%)"} {
		if !strings.Contains(body, want) {
			t.Errorf("ops dashboard lacks %q", want)
		}
	}
}

func TestHealthIsShown(t *testing.T) {
	db := testDB(t)
	checker := database.NewHealthChecker(db, 2*time.Second)

	h := mount(t, Config{Health: checker}, admin.AllowAll)
	body := get(t, h, "/p/ops").Body.String()

	if !strings.Contains(body, "Health") || !strings.Contains(body, "Connections") {
		t.Fatalf("the health panel is missing:\n%s", body)
	}
}

// spanEpoch is a fixed "now" for the fake spans.
var spanEpoch = time.Now()

// fakeSpan is the smallest thing that satisfies what the recorder reads.
type fakeSpan struct {
	sdktrace.ReadOnlySpan

	name    string
	kind    trace.SpanKind
	dur     time.Duration
	failed  bool
	message string
	attrs   []attribute.KeyValue
}

func (s fakeSpan) Name() string             { return s.name }
func (s fakeSpan) SpanKind() trace.SpanKind { return s.kind }

// Fixed, so the duration is exactly what the test asked for. Computing both
// ends from time.Now() gives a duration a few hundred microseconds short, which
// is invisible until a test compares one.
func (s fakeSpan) StartTime() time.Time             { return spanEpoch.Add(-s.dur) }
func (s fakeSpan) EndTime() time.Time               { return spanEpoch }
func (s fakeSpan) Attributes() []attribute.KeyValue { return s.attrs }

func (s fakeSpan) Status() sdktrace.Status {
	if s.failed {
		return sdktrace.Status{Code: codes.Error, Description: s.message}
	}
	return sdktrace.Status{Code: codes.Ok}
}

// The dashboard in Swedish, and the failure mode that hid behind a template
// error: a page that renders the wrong thing without failing loudly.
//
// Converting these templates broke the health panel, because `{{.T}}` inside a
// `{{with}}` block binds the dot to the block's value rather than the page. The
// render errored, every note vanished, and nothing said so. This test looks for
// the notes rather than for a status code.
func TestTheOpsDashboardTranslates(t *testing.T) {
	catalogue := i18n.NewWithFramework(language.English)
	catalogue.SetString(language.Swedish, "ops.health", "Hälsa")
	catalogue.SetString(language.Swedish, "ops.job_queues", "Jobbköer")
	catalogue.SetString(language.Swedish, "ops.no_queues_configured", "Inga köer är konfigurerade.")

	db := testDB(t)
	panel := admin.New(admin.Config{Authorizer: admin.AllowAll, Title: "Ops"})
	panel.AddPage(Page(Config{Health: database.NewHealthChecker(db, 2*time.Second)}))

	h := catalogue.Middleware(panel.Handler("/_admin"))

	r := httptest.NewRequest("GET", "/p/ops", nil)
	r.Header.Set("Accept-Language", "sv")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)

	body := rec.Body.String()

	for _, want := range []string{"Hälsa", "Jobbköer", "Inga köer är konfigurerade."} {
		if !strings.Contains(body, want) {
			t.Errorf("the Swedish dashboard does not contain %q", want)
		}
	}
	// A raw key on the page means a lookup failed silently. Checked against
	// the keys rather than the prefix, because the notes legitimately mention
	// ops.NewRecorder and otel.WrapDB as things to go and call.
	for _, key := range []string{"ops.health", "ops.job_queues", "ops.status", "ops.errors", "ops.scheduled_jobs"} {
		if strings.Contains(body, key) {
			t.Errorf("the raw key %q reached the page", key)
		}
	}
}

func TestWebhookDeliveriesAreShownInOpsDashboardWithoutSecrets(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	q := jobs.NewSQLQueue(db, "default", jobs.DialectSQLite)
	if err := q.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultWorkers = 1
	cfg.MaxQueueSize = 0
	cfg.NewQueue = func(string) jobs.Queue { return q }
	jm := jobs.NewJobManager(cfg)

	fake := httpclient.NewFake()
	fake.On(http.MethodPost, "https://hooks.customer.example/services/T000/SECRET_PATH?token=ops_query_secret").Respond(http.StatusBadGateway, "upstream gateway down")

	out, err := webhook.NewOutbound(db, jobs.DialectSQLite, jm,
		webhook.WithOutboundHTTPClient(httpclient.New(httpclient.WithTransport(fake), httpclient.WithRetries(0))),
		webhook.WithRetryDelays(),
		webhook.WithDisableAfter(0),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	const secret = "whsec_super_secret_never_show_in_ops"
	if _, err := out.CreateEndpoint(ctx, webhook.EndpointInput{
		SubscriberID: "cust-1",
		URL:          "https://hooks.customer.example/services/T000/SECRET_PATH?token=ops_query_secret",
		Secret:       secret,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Dispatch(ctx, "cust-1", "order.shipped", map[string]any{"order": 42}); err != nil {
		t.Fatal(err)
	}

	if err := jm.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = jm.Shutdown(stopCtx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if recent, err := out.RecentDeliveries(ctx, 5); err == nil && len(recent) == 1 && recent[0].Attempts == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	h := mount(t, Config{Webhooks: out}, admin.AllowAll)
	body := get(t, h, "/p/ops").Body.String()

	for _, want := range []string{
		"Webhook deliveries",
		"order.shipped",
		"https://hooks.customer.example",
		"502",
		"upstream gateway down",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("ops page missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, secret) {
		t.Fatalf("ops page leaked webhook signing secret!")
	}
	if strings.Contains(body, "ops_query_secret") || strings.Contains(body, "SECRET_PATH") {
		t.Fatalf("ops page leaked URL path or query token!")
	}
}

// The retry and discard forms carry the panel's CSRF token, or a panel behind
// tjo's CSRF middleware refuses them (#242).
func TestFailedJobFormsCarryTheCSRFToken(t *testing.T) {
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

	panel := admin.New(admin.Config{
		Authorizer: admin.AllowAll, Title: "Ops Test",
		CSRFToken: func(*http.Request) string { return "tok-ops" },
	})
	panel.AddPage(Page(Config{Queues: []*jobs.SQLQueue{queue}}))
	body := get(t, panel.Handler("/_admin"), "/p/ops").Body.String()

	forms := regexp.MustCompile(`(?is)<form method="POST".*?</form>`).FindAllString(body, -1)
	if len(forms) != 2 {
		t.Fatalf("%d POST forms rendered, want 2 (retry and discard)", len(forms))
	}
	for _, f := range forms {
		if !strings.Contains(f, `name="csrf_token" value="tok-ops"`) {
			t.Errorf("a failed-job form has no CSRF token:\n%s", f)
		}
	}
}

// Regression (#369): handlePost routes through the named queue, so a job id
// from another queue (here "billing", which the dashboard was never given)
// must not be retried or discarded via "default".
func TestJobFromAnotherQueueCannotBeTouched(t *testing.T) {
	for _, action := range []string{"retry", "discard"} {
		t.Run(action, func(t *testing.T) {
			db := testDB(t)
			ctx := context.Background()
			def := testQueue(t, db)
			billing := jobs.NewSQLQueue(db, "billing", jobs.DialectSQLite)

			job := jobs.NewJob("charge", "billing", nil)
			job.MaxAttempts = 1
			if err := billing.Push(job); err != nil {
				t.Fatal(err)
			}
			claimed, err := billing.TryPop(ctx, "w")
			if err != nil || claimed == nil {
				t.Fatalf("pop: %v", err)
			}
			if err := billing.Fail(ctx, claimed, errors.New("card declined")); err != nil {
				t.Fatal(err)
			}

			h := mount(t, Config{Queues: []*jobs.SQLQueue{def}}, admin.AllowAll)
			res := post(t, h, "/p/ops", url.Values{
				"queue":  {"default"},
				"job":    {job.ID},
				"action": {action},
			})

			if res.Code == http.StatusSeeOther {
				t.Errorf("POST queue=default action=%s on billing job succeeded with 303 redirect", action)
			}
			if got := billing.CountByStatus(jobs.JobStatusFailed); got != 1 {
				t.Fatalf("POST queue=default action=%s modified billing's failed job (status %d); failed jobs left on billing: %d", action, res.Code, got)
			}
		})
	}
}
