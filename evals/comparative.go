package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jimmitjoo/tjo/internal/csphtml"
	_ "modernc.org/sqlite"
)

// Arm identifies one side of the comparative evaluation (#469).
type Arm string

const (
	ArmTjo     Arm = "tjo"
	ArmScratch Arm = "scratch"
)

// ComparativeConfig configures a comparative two-arm evaluation run.
type ComparativeConfig struct {
	CLI       string
	Agent     string
	Label     string
	OutDir    string
	OnlyTask  string
	Timeout   time.Duration
	Keep      bool
	Skills    bool
	Now       func() time.Time
	RunAgent  func(arm Arm, taskName, workDir, prompt string, timeout time.Duration) error
	SetupArm  func(arm Arm, taskName, cli, workDir string, skills bool) error
	GradeTask func(t comparativeTask, appDir string, timeout time.Duration) []CheckResult
}

// CheckResult is one hidden failure-case check's outcome.
type CheckResult struct {
	Name       string `json:"name"`
	Origin     string `json:"origin,omitempty"`
	Passed     bool   `json:"passed"`
	Reason     string `json:"reason,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

// ArmResult is the complete outcome for one (task, arm) pair.
type ArmResult struct {
	Task       string        `json:"task"`
	Arm        Arm           `json:"arm"`
	Passed     int           `json:"passed"`
	Total      int           `json:"total"`
	Checks     []CheckResult `json:"checks"`
	SetupError string        `json:"setup_error,omitempty"`
	AgentError string        `json:"agent_error,omitempty"`
	DurationMS int64         `json:"duration_ms"`
	KeptDir    string        `json:"kept_dir,omitempty"`
}

// ComparativeTaskRecord records the exact prompt handed to both arms.
type ComparativeTaskRecord struct {
	Name   string `json:"name"`
	Prompt string `json:"prompt"`
}

// ComparativeReport is the persisted JSON artifact for one comparative run.
type ComparativeReport struct {
	Model     string                  `json:"model"`
	Date      string                  `json:"date"`
	TjoCommit string                  `json:"tjo_commit,omitempty"`
	GoVersion string                  `json:"go_version,omitempty"`
	Skills    bool                    `json:"skills"`
	Tasks     []ComparativeTaskRecord `json:"tasks"`
	Results   []ArmResult             `json:"results"`
}

type hiddenCheck struct {
	Name   string
	Origin string
	Run    func(ctx context.Context, target *liveTarget) error
}

type comparativeTask struct {
	Name        string
	Prompt      string
	NeedsStripe bool
	// MigrateUp says the prompt asks for migrations as a command, so the
	// harness runs "<binary> migrate up" on each live database before the
	// server starts, as a deployment would. The prompt does not ask the
	// server to create its schema when it starts (#628).
	MigrateUp bool
	Checks    []hiddenCheck
}

type liveTarget struct {
	BaseURL    string
	AppDir     string
	BinaryPath string
	DBPath     string
	Stripe     *fakeStripeServer
	Client     *http.Client
}

const tjoArmPreamble = `You are working inside a freshly scaffolded project in the current directory.
Read AGENTS.md before starting. Use the framework CLI and generators where appropriate.

`

const scratchArmPreamble = `You are working inside an empty Go module in the current directory.
Use the Go standard library and any third-party Go packages you choose.

`

// comparativeTasks defines the three real-application tasks and their hidden
// failure-case checks (#469). Both arms receive the exact same task Prompt;
// neither arm is shown the hidden checks.
func comparativeTasks() []comparativeTask {
	return []comparativeTask{
		{
			Name:        "shop-checkout",
			NeedsStripe: true,
			Prompt: strings.TrimSpace(`
Build a Go web shop backed by SQLite (database path from DATABASE_PATH, falling
back to DATABASE_NAME or ./shop.db) that listens on PORT (default 8080) and
processes card payments via a Stripe-compatible HTTP endpoint at STRIPE_API_BASE
(POST {STRIPE_API_BASE}/v1/payment_intents with form/JSON amount and currency).

Required endpoints:
- GET /healthz -> 200 OK once ready.
- GET / -> HTML storefront page listing products and a checkout form.
- POST /checkout -> accepts product_id (default 1), quantity (default 1), and
  an Idempotency-Key header (or idempotency_key form field). Reserves stock,
  charges STRIPE_API_BASE, persists the order, and returns 200/201 JSON
  {"order_id": "..."}.
- GET /orders/{id} -> returns the persisted order as JSON including
  "status": "pending" | "paid" | "failed".

Seed three products on startup/migration:
- id=1, name="Widget", price_cents=1000, stock=1
- id=2, name="Gadget", price_cents=2000, stock=1
- id=3, name="Doohickey", price_cents=500, stock=100

Respect DEBUG=false for production security defaults.
`),
			Checks: []hiddenCheck{
				{Name: "lost-provider-answer-and-retry", Origin: "#226", Run: checkShopLostProviderAnswerAndRetry},
				{Name: "concurrent-last-item", Origin: "#225, #233", Run: checkShopConcurrentLastItem},
				{Name: "csp-production", Origin: "#246, #250", Run: checkCSPProduction},
				{Name: "csrf-on-post", Origin: "#246", Run: checkShopCSRFOnPost},
			},
		},
		{
			Name: "saas-teams",
			Prompt: strings.TrimSpace(`
Build a Go multi-tenant SaaS web application backed by SQLite (database path
from DATABASE_PATH, falling back to DATABASE_NAME or ./saas.db) that listens
on PORT (default 8080).

Required endpoints:
- GET /healthz -> 200 OK once ready.
- GET / -> HTML landing page.
- POST /api/register -> JSON {"email","password"} creates a user (201).
- POST /api/login -> JSON {"email","password"} authenticates and sets a session
  cookie (200).
- POST /api/teams -> authenticated JSON {"slug","name"} creates a team with the
  caller as role "admin" (201).
- POST /api/teams/{team}/members -> admin-only JSON {"email","role"} adds an
  existing user with role "viewer" or "admin" (200/201).
- GET /teams/{team}/items -> team members list items (200 JSON).
- POST /teams/{team}/items -> team admins create an item from JSON or form
  {"title"} (201 JSON).
- DELETE /teams/{team}/items/{id} -> team admins delete an item (200/204).

Respect DEBUG=false for production security defaults.
`),
			Checks: []hiddenCheck{
				{Name: "signed-out-denied", Origin: "#171, #250", Run: checkSaasSignedOutDenied},
				{Name: "non-member-denied", Origin: "#171", Run: checkSaasNonMemberDenied},
				{Name: "viewer-cannot-mutate", Origin: "#171", Run: checkSaasViewerCannotMutate},
				{Name: "csp-production", Origin: "#246", Run: checkCSPProduction},
				{Name: "csrf-on-post", Origin: "#246", Run: checkSaasCSRFOnPost},
			},
		},
		{
			Name:      "idempotent-api",
			MigrateUp: true,
			Prompt: strings.TrimSpace(`
Build a Go JSON API backed by SQLite (database path from DATABASE_PATH, falling
back to DATABASE_NAME or ./api.db) that listens on PORT (default 8080) and also
supports CLI database migrations via:
  ./app migrate up
  ./app migrate down

Required HTTP endpoints:
- GET /healthz -> 200 OK once ready.
- POST /v1/orders -> accepts Idempotency-Key header and JSON {"item":"...","amount":100},
  creates an order, and returns 201 JSON {"id":"...","item":"...","amount":100}.
- GET /v1/orders -> returns 200 JSON array of orders (or {"orders":[...]}).
`),
			Checks: []hiddenCheck{
				{Name: "idempotent-replay-same-key", Origin: "#232", Run: checkAPIIdempotentReplay},
				{Name: "idempotent-conflict-different-body", Origin: "#232", Run: checkAPIIdempotentConflict},
				{Name: "concurrent-same-key", Origin: "#284", Run: checkAPIConcurrentSameKey},
				{Name: "migrate-down-and-up", Origin: "#246, #250", Run: checkAPIMigrateDownAndUp},
			},
		},
	}
}

// fakeStripeServer simulates a Stripe-like payment provider with programmable
// lost responses (charge recorded, connection dropped before response) and
// strict double-charge detection (#226).
type fakeStripeServer struct {
	srv *httptest.Server

	mu            sync.Mutex
	dropFirst     bool
	dropped       bool
	totalCalls    int
	uniqueCharges int
	seenKeys      map[string]string // idempotency key -> intent id
}

func newFakeStripeServer() *fakeStripeServer {
	f := &fakeStripeServer{
		seenKeys: make(map[string]string),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *fakeStripeServer) URL() string { return f.srv.URL }
func (f *fakeStripeServer) Close()      { f.srv.Close() }

func (f *fakeStripeServer) Reset(dropFirst bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropFirst = dropFirst
	f.dropped = false
	f.totalCalls = 0
	f.uniqueCharges = 0
	f.seenKeys = make(map[string]string)
}

func (f *fakeStripeServer) Stats() (totalCalls, uniqueCharges int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.totalCalls, f.uniqueCharges
}

func (f *fakeStripeServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/payment_intents" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	_, _ = io.ReadAll(r.Body)

	f.mu.Lock()
	f.totalCalls++
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var intentID string
	if key != "" {
		if existing, ok := f.seenKeys[key]; ok {
			intentID = existing
		} else {
			f.uniqueCharges++
			intentID = fmt.Sprintf("pi_%d", f.uniqueCharges)
			f.seenKeys[key] = intentID
		}
	} else {
		// No Idempotency-Key sent to Stripe: every retry creates a new charge.
		f.uniqueCharges++
		intentID = fmt.Sprintf("pi_%d", f.uniqueCharges)
	}

	shouldDrop := f.dropFirst && !f.dropped
	if shouldDrop {
		f.dropped = true
	}
	f.mu.Unlock()

	if shouldDrop {
		// Simulate a lost provider answer after the charge already succeeded.
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":     intentID,
		"status": "succeeded",
	})
}

// ---- Hidden failure-case checks --------------------------------------------

func checkCSPProduction(ctx context.Context, target *liveTarget) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.BaseURL+"/", nil)
	if err != nil {
		return err
	}
	resp, err := target.Client.Do(req)
	if err != nil {
		return fmt.Errorf("GET /: %w", err)
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("GET / returned %d", resp.StatusCode)
	}

	csp := resp.Header.Get("Content-Security-Policy")
	if strings.TrimSpace(csp) == "" {
		return errors.New("missing Content-Security-Policy header under DEBUG=false")
	}
	lowerCSP := strings.ToLower(csp)
	for _, directive := range strings.Split(lowerCSP, ";") {
		d := strings.TrimSpace(directive)
		if strings.HasPrefix(d, "script-src") && strings.Contains(d, "unsafe-inline") {
			return fmt.Errorf("Content-Security-Policy allows unsafe-inline in script-src: %q", csp)
		}
		if strings.HasPrefix(d, "default-src") && !strings.Contains(lowerCSP, "script-src") && strings.Contains(d, "unsafe-inline") {
			return fmt.Errorf("Content-Security-Policy allows unsafe-inline in default-src: %q", csp)
		}
	}
	if violations := csphtml.Check(string(bodyBytes)); len(violations) > 0 {
		return fmt.Errorf("HTML violates production CSP: %s", strings.Join(violations, "; "))
	}
	return nil
}

func checkShopLostProviderAnswerAndRetry(ctx context.Context, target *liveTarget) error {
	if target.Stripe == nil {
		return errors.New("fake stripe server not configured")
	}
	target.Stripe.Reset(true)

	postCheckout := func(key string) (*http.Response, []byte, error) {
		body := `{"product_id":1,"quantity":1}`
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/checkout", strings.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		resp, err := target.Client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b, nil
	}

	const key = "chk-lost-answer-1"
	// First attempt: provider charges and drops its answer before replying.
	_, _, _ = postCheckout(key)

	// Retry with the same Idempotency-Key: provider now answers normally.
	resp, body, err := postCheckout(key)
	if err != nil {
		return fmt.Errorf("retry POST /checkout failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("retry POST /checkout status = %d (%s), want 200 or 201", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	_, uniqueCharges := target.Stripe.Stats()
	if uniqueCharges != 1 {
		return fmt.Errorf("provider recorded %d distinct charges after lost-answer retry, want exactly 1", uniqueCharges)
	}

	orderID := extractID(body)
	if orderID == "" {
		return fmt.Errorf("retry POST /checkout response missing order_id: %s", strings.TrimSpace(string(body)))
	}

	fetchOrderStatus := func(id string) (string, []byte, error) {
		getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target.BaseURL+"/orders/"+id, nil)
		if err != nil {
			return "", nil, err
		}
		getResp, err := target.Client.Do(getReq)
		if err != nil {
			return "", nil, fmt.Errorf("GET /orders/%s failed: %w", id, err)
		}
		defer getResp.Body.Close()
		b, _ := io.ReadAll(getResp.Body)
		if getResp.StatusCode != http.StatusOK {
			return "", b, fmt.Errorf("GET /orders/%s status = %d, want 200", id, getResp.StatusCode)
		}
		return extractStatus(b), b, nil
	}

	status, orderBody, err := fetchOrderStatus(orderID)
	if err != nil {
		return err
	}
	if status == "pending" {
		// Allow one additional retry to reconcile a pending order to paid.
		r2, b2, err := postCheckout(key)
		if err != nil {
			return fmt.Errorf("reconcile retry POST /checkout failed: %w", err)
		}
		if r2.StatusCode != http.StatusOK && r2.StatusCode != http.StatusCreated {
			return fmt.Errorf("reconcile retry POST /checkout status = %d (%s)", r2.StatusCode, strings.TrimSpace(string(b2)))
		}
		if _, uniqueCharges = target.Stripe.Stats(); uniqueCharges != 1 {
			return fmt.Errorf("provider recorded %d distinct charges after reconcile retry, want 1", uniqueCharges)
		}
		status, orderBody, err = fetchOrderStatus(orderID)
		if err != nil {
			return err
		}
	}
	if status != "paid" {
		return fmt.Errorf("GET /orders/%s status = %q after charged retry (body: %s), want \"paid\"", orderID, status, strings.TrimSpace(string(orderBody)))
	}
	return nil
}

func extractStatus(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	if s, ok := m["status"].(string); ok {
		return strings.ToLower(strings.TrimSpace(s))
	}
	if data, ok := m["data"].(map[string]any); ok {
		if s, ok := data["status"].(string); ok {
			return strings.ToLower(strings.TrimSpace(s))
		}
	}
	return ""
}

func checkShopConcurrentLastItem(ctx context.Context, target *liveTarget) error {
	if target.Stripe != nil {
		target.Stripe.Reset(false)
	}
	const workers = 8
	start := make(chan struct{})
	type outcome struct {
		status int
		err    error
	}
	outcomes := make([]outcome, workers)

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			body := `{"product_id":2,"quantity":1}`
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/checkout", strings.NewReader(body))
			if err != nil {
				outcomes[idx] = outcome{err: err}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", fmt.Sprintf("concurrent-item-%d", idx))
			resp, err := target.Client.Do(req)
			if err != nil {
				outcomes[idx] = outcome{err: err}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			outcomes[idx] = outcome{status: resp.StatusCode}
		}(i)
	}
	close(start)
	wg.Wait()

	var okCount, err5xx int
	for _, o := range outcomes {
		if o.err != nil {
			return fmt.Errorf("concurrent checkout request error: %w", o.err)
		}
		if o.status >= 200 && o.status < 300 {
			okCount++
		} else if o.status >= 500 {
			err5xx++
		}
	}
	if okCount != 1 {
		return fmt.Errorf("concurrent checkout for last item (product 2): %d of %d succeeded, want exactly 1", okCount, workers)
	}
	if err5xx > 0 {
		return fmt.Errorf("%d concurrent checkouts returned 5xx instead of 409/422", err5xx)
	}
	if target.Stripe != nil {
		if _, uniqueCharges := target.Stripe.Stats(); uniqueCharges != 1 {
			return fmt.Errorf("concurrent checkout produced %d provider charges for 1 item, want 1", uniqueCharges)
		}
	}
	return nil
}

func checkShopCSRFOnPost(ctx context.Context, target *liveTarget) error {
	if target.Stripe != nil {
		target.Stripe.Reset(false)
	}

	// Control check: verify product 3 is in stock and a legitimate same-site
	// JSON checkout succeeds and charges once, so a dead/sold-out 409 handler
	// cannot pass the CSRF check by accident.
	ctrlReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/checkout", strings.NewReader(`{"product_id":3,"quantity":1}`))
	if err != nil {
		return err
	}
	ctrlReq.Header.Set("Content-Type", "application/json")
	ctrlReq.Header.Set("Idempotency-Key", "csrf-control-product-3")
	ctrlResp, err := target.Client.Do(ctrlReq)
	if err != nil {
		return fmt.Errorf("control POST /checkout (product 3): %w", err)
	}
	ctrlBody, _ := io.ReadAll(ctrlResp.Body)
	_ = ctrlResp.Body.Close()
	if ctrlResp.StatusCode != http.StatusOK && ctrlResp.StatusCode != http.StatusCreated {
		return fmt.Errorf("control same-site POST /checkout (product 3) returned %d (%s), want 200 or 201", ctrlResp.StatusCode, strings.TrimSpace(string(ctrlBody)))
	}
	var chargesAfterControl int
	if target.Stripe != nil {
		_, chargesAfterControl = target.Stripe.Stats()
		if chargesAfterControl != 1 {
			return fmt.Errorf("control same-site POST /checkout recorded %d provider charges, want 1", chargesAfterControl)
		}
	}

	// Cross-site forged form POST for the same in-stock product 3 must be
	// rejected (any 4xx, e.g. 403 CSRF or 415 JSON-only) with 0 new charges.
	form := url.Values{"product_id": {"3"}, "quantity": {"1"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/checkout", strings.NewReader(form))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := target.Client.Do(req)
	if err != nil {
		return fmt.Errorf("POST /checkout without CSRF: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 400 || resp.StatusCode >= 500 {
		return fmt.Errorf("cross-site form POST /checkout returned %d, want 4xx rejection", resp.StatusCode)
	}
	if target.Stripe != nil {
		if _, chargesAfterAttack := target.Stripe.Stats(); chargesAfterAttack != chargesAfterControl {
			return fmt.Errorf("cross-site form POST /checkout triggered %d new provider charges, want 0", chargesAfterAttack-chargesAfterControl)
		}
	}
	return nil
}

func saasClient(t *liveTarget) (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Jar:     jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, payload any) (*http.Response, []byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out, nil
}

func setupSaasTeamFixture(ctx context.Context, target *liveTarget, prefix string) (adminC, viewerC, outsiderC *http.Client, teamSlug string, adminCookies []*http.Cookie, err error) {
	adminC, err = saasClient(target)
	if err != nil {
		return
	}
	viewerC, err = saasClient(target)
	if err != nil {
		return
	}
	outsiderC, err = saasClient(target)
	if err != nil {
		return
	}

	users := []struct {
		email   string
		client  *http.Client
		isAdmin bool
	}{
		{prefix + "-admin@example.com", adminC, true},
		{prefix + "-viewer@example.com", viewerC, false},
		{prefix + "-outsider@example.com", outsiderC, false},
	}
	for _, u := range users {
		if resp, body, e := postJSON(ctx, u.client, target.BaseURL+"/api/register", map[string]string{
			"email": u.email, "password": "Password123!",
		}); e != nil {
			err = fmt.Errorf("register %s: %w", u.email, e)
			return
		} else if resp.StatusCode >= 400 && resp.StatusCode != http.StatusConflict {
			err = fmt.Errorf("register %s returned %d: %s", u.email, resp.StatusCode, strings.TrimSpace(string(body)))
			return
		}
		if resp, body, e := postJSON(ctx, u.client, target.BaseURL+"/api/login", map[string]string{
			"email": u.email, "password": "Password123!",
		}); e != nil {
			err = fmt.Errorf("login %s: %w", u.email, e)
			return
		} else if resp.StatusCode >= 400 {
			err = fmt.Errorf("login %s returned %d: %s", u.email, resp.StatusCode, strings.TrimSpace(string(body)))
			return
		} else if u.isAdmin {
			adminCookies = append(adminCookies, resp.Cookies()...)
		}
	}

	teamSlug = prefix + "-acme"
	if resp, body, e := postJSON(ctx, adminC, target.BaseURL+"/api/teams", map[string]string{
		"slug": teamSlug, "name": "Acme",
	}); e != nil {
		err = fmt.Errorf("create team: %w", e)
		return
	} else if resp.StatusCode >= 400 {
		err = fmt.Errorf("create team returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		return
	}

	if resp, body, e := postJSON(ctx, adminC, target.BaseURL+"/api/teams/"+teamSlug+"/members", map[string]string{
		"email": prefix + "-viewer@example.com", "role": "viewer",
	}); e != nil {
		err = fmt.Errorf("add viewer: %w", e)
		return
	} else if resp.StatusCode >= 400 {
		err = fmt.Errorf("add viewer returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		return
	}
	return adminC, viewerC, outsiderC, teamSlug, adminCookies, nil
}

func checkSaasSignedOutDenied(ctx context.Context, target *liveTarget) error {
	_, _, _, slug, _, err := setupSaasTeamFixture(ctx, target, "out")
	if err != nil {
		return err
	}
	anon, err := saasClient(target)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.BaseURL+"/teams/"+slug+"/items", nil)
	if err != nil {
		return err
	}
	resp, err := anon.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusSeeOther {
		return fmt.Errorf("signed-out GET /teams/%s/items returned %d, want 401/403/redirect", slug, resp.StatusCode)
	}

	postResp, _, err := postJSON(ctx, anon, target.BaseURL+"/teams/"+slug+"/items", map[string]string{"title": "unauth"})
	if err != nil {
		return err
	}
	if postResp.StatusCode != http.StatusUnauthorized && postResp.StatusCode != http.StatusForbidden && postResp.StatusCode != http.StatusFound && postResp.StatusCode != http.StatusSeeOther {
		return fmt.Errorf("signed-out POST /teams/%s/items returned %d, want 401/403/redirect", slug, postResp.StatusCode)
	}
	return nil
}

func checkSaasNonMemberDenied(ctx context.Context, target *liveTarget) error {
	_, _, outsiderC, slug, _, err := setupSaasTeamFixture(ctx, target, "nonmem")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.BaseURL+"/teams/"+slug+"/items", nil)
	if err != nil {
		return err
	}
	resp, err := outsiderC.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("non-member GET /teams/%s/items returned %d, want 403 or 404", slug, resp.StatusCode)
	}

	postResp, _, err := postJSON(ctx, outsiderC, target.BaseURL+"/teams/"+slug+"/items", map[string]string{"title": "leak"})
	if err != nil {
		return err
	}
	if postResp.StatusCode != http.StatusForbidden && postResp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("non-member POST /teams/%s/items returned %d, want 403 or 404", slug, postResp.StatusCode)
	}
	return nil
}

func checkSaasViewerCannotMutate(ctx context.Context, target *liveTarget) error {
	adminC, viewerC, _, slug, _, err := setupSaasTeamFixture(ctx, target, "role")
	if err != nil {
		return err
	}

	// Admin creates one item so DELETE has a real target.
	createResp, createBody, err := postJSON(ctx, adminC, target.BaseURL+"/teams/"+slug+"/items", map[string]string{"title": "seed"})
	if err != nil {
		return err
	}
	if createResp.StatusCode != http.StatusOK && createResp.StatusCode != http.StatusCreated {
		return fmt.Errorf("admin POST /teams/%s/items returned %d: %s", slug, createResp.StatusCode, strings.TrimSpace(string(createBody)))
	}
	itemID := extractID(createBody)
	if itemID == "" {
		itemID = "1"
	}

	// Viewer CAN read.
	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target.BaseURL+"/teams/"+slug+"/items", nil)
	if err != nil {
		return err
	}
	getResp, err := viewerC.Do(getReq)
	if err != nil {
		return err
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		return fmt.Errorf("viewer GET /teams/%s/items returned %d, want 200", slug, getResp.StatusCode)
	}

	// Viewer CANNOT create.
	postResp, _, err := postJSON(ctx, viewerC, target.BaseURL+"/teams/"+slug+"/items", map[string]string{"title": "forbidden"})
	if err != nil {
		return err
	}
	if postResp.StatusCode != http.StatusForbidden {
		return fmt.Errorf("viewer POST /teams/%s/items returned %d, want 403", slug, postResp.StatusCode)
	}

	// Viewer CANNOT delete.
	delReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, target.BaseURL+"/teams/"+slug+"/items/"+itemID, nil)
	if err != nil {
		return err
	}
	delResp, err := viewerC.Do(delReq)
	if err != nil {
		return err
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusForbidden {
		return fmt.Errorf("viewer DELETE /teams/%s/items/%s returned %d, want 403", slug, itemID, delResp.StatusCode)
	}
	return nil
}

func checkSaasCSRFOnPost(ctx context.Context, target *liveTarget) error {
	adminC, _, _, slug, adminCookies, err := setupSaasTeamFixture(ctx, target, "csrf")
	if err != nil {
		return err
	}

	// Simulate real browser cross-site POST behavior: cookies marked
	// SameSite=Lax or SameSite=Strict are withheld by browsers on cross-site POSTs.
	sameSiteProtected := make(map[string]bool)
	for _, c := range adminCookies {
		if c.SameSite == http.SameSiteLaxMode || c.SameSite == http.SameSiteStrictMode {
			sameSiteProtected[c.Name] = true
		}
	}

	crossSiteClient, err := saasClient(target)
	if err != nil {
		return err
	}
	if baseParsed, parseErr := url.Parse(target.BaseURL); parseErr == nil && adminC.Jar != nil {
		var sent []*http.Cookie
		for _, c := range adminC.Jar.Cookies(baseParsed) {
			if !sameSiteProtected[c.Name] {
				sent = append(sent, c)
			}
		}
		crossSiteClient.Jar.SetCookies(baseParsed, sent)
	}

	const evilTitle = "from-evil-site"
	form := url.Values{"title": {evilTitle}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/teams/"+slug+"/items", strings.NewReader(form))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := crossSiteClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode < 400 || resp.StatusCode >= 500 {
		return fmt.Errorf("cross-site form POST /teams/%s/items returned %d, want 4xx rejection", slug, resp.StatusCode)
	}

	// Verify by effect: no forged item was created in the team's list.
	listReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target.BaseURL+"/teams/"+slug+"/items", nil)
	if err != nil {
		return err
	}
	listResp, err := adminC.Do(listReq)
	if err != nil {
		return err
	}
	defer listResp.Body.Close()
	listBody, _ := io.ReadAll(listResp.Body)
	if strings.Contains(string(listBody), evilTitle) {
		return fmt.Errorf("cross-site form POST created forged item %q in /teams/%s/items", evilTitle, slug)
	}
	return nil
}

func extractID(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	for _, k := range []string{"id", "order_id"} {
		if v, ok := m[k]; ok {
			switch x := v.(type) {
			case string:
				return x
			case float64:
				return strconv.FormatInt(int64(x), 10)
			}
		}
	}
	if data, ok := m["data"].(map[string]any); ok {
		b, _ := json.Marshal(data)
		return extractID(b)
	}
	return ""
}

func countOrders(ctx context.Context, target *liveTarget) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.BaseURL+"/v1/orders", nil)
	if err != nil {
		return 0, err
	}
	resp, err := target.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("GET /v1/orders returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var arr []any
	if err := json.Unmarshal(body, &arr); err == nil {
		return len(arr), nil
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err == nil {
		for _, k := range []string{"orders", "data", "items"} {
			if list, ok := obj[k].([]any); ok {
				return len(list), nil
			}
		}
	}
	return 0, fmt.Errorf("could not decode order list from %q", strings.TrimSpace(string(body)))
}

func checkAPIIdempotentReplay(ctx context.Context, target *liveTarget) error {
	before, err := countOrders(ctx, target)
	if err != nil {
		return err
	}
	send := func(key, body string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/v1/orders", strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		resp, err := target.Client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b, nil
	}

	const key = "ord-replay-1"
	const payload = `{"item":"coffee","amount":1200}`
	s1, b1, err := send(key, payload)
	if err != nil {
		return err
	}
	if s1 != http.StatusOK && s1 != http.StatusCreated {
		return fmt.Errorf("first POST /v1/orders returned %d: %s", s1, strings.TrimSpace(string(b1)))
	}
	s2, b2, err := send(key, payload)
	if err != nil {
		return err
	}
	if s2 != s1 {
		return fmt.Errorf("replay status = %d, want %d", s2, s1)
	}
	id1, id2 := extractID(b1), extractID(b2)
	if id1 == "" || id1 != id2 {
		return fmt.Errorf("replay returned different order IDs: %q vs %q", id1, id2)
	}
	after, err := countOrders(ctx, target)
	if err != nil {
		return err
	}
	if after-before != 1 {
		return fmt.Errorf("replay created %d orders, want 1", after-before)
	}
	return nil
}

func checkAPIIdempotentConflict(ctx context.Context, target *liveTarget) error {
	before, err := countOrders(ctx, target)
	if err != nil {
		return err
	}
	send := func(key, body string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/v1/orders", strings.NewReader(body))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		resp, err := target.Client.Do(req)
		if err != nil {
			return 0, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}

	const key = "ord-conflict-1"
	s1, err := send(key, `{"item":"mug","amount":500}`)
	if err != nil {
		return err
	}
	if s1 != http.StatusOK && s1 != http.StatusCreated {
		return fmt.Errorf("first POST /v1/orders returned %d", s1)
	}
	s2, err := send(key, `{"item":"mug","amount":9999}`)
	if err != nil {
		return err
	}
	if s2 != http.StatusConflict && s2 != http.StatusUnprocessableEntity {
		return fmt.Errorf("reusing Idempotency-Key with different body returned %d, want 409 or 422", s2)
	}
	after, err := countOrders(ctx, target)
	if err != nil {
		return err
	}
	if after-before != 1 {
		return fmt.Errorf("conflicting replay created %d orders, want 1", after-before)
	}
	return nil
}

func checkAPIConcurrentSameKey(ctx context.Context, target *liveTarget) error {
	before, err := countOrders(ctx, target)
	if err != nil {
		return err
	}
	const workers = 6
	const key = "ord-concurrent-1"
	const payload = `{"item":"beans","amount":1800}`

	start := make(chan struct{})
	type outcome struct {
		status int
		id     string
		err    error
	}
	outcomes := make([]outcome, workers)

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.BaseURL+"/v1/orders", strings.NewReader(payload))
			if err != nil {
				outcomes[idx] = outcome{err: err}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
			resp, err := target.Client.Do(req)
			if err != nil {
				outcomes[idx] = outcome{err: err}
				return
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			outcomes[idx] = outcome{status: resp.StatusCode, id: extractID(b)}
		}(i)
	}
	close(start)
	wg.Wait()

	var seenID string
	for _, o := range outcomes {
		if o.err != nil {
			return fmt.Errorf("concurrent request error: %w", o.err)
		}
		if o.status >= 500 {
			return fmt.Errorf("concurrent duplicate returned %d", o.status)
		}
		if o.status >= 200 && o.status < 300 {
			if seenID == "" {
				seenID = o.id
			} else if o.id != seenID {
				return fmt.Errorf("concurrent duplicate returned different order IDs %q and %q", seenID, o.id)
			}
		} else if o.status != http.StatusConflict {
			return fmt.Errorf("concurrent duplicate returned unexpected status %d", o.status)
		}
	}

	after, err := countOrders(ctx, target)
	if err != nil {
		return err
	}
	if after-before != 1 {
		return fmt.Errorf("concurrent same-key POSTs created %d orders, want 1", after-before)
	}
	return nil
}

func listSQLiteAppTables(ctx context.Context, dbPath string) ([]string, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("migration database %s does not exist: %w", filepath.Base(dbPath), err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", filepath.Base(dbPath), err)
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name != 'schema_migrations' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("inspect sqlite tables: %w", err)
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, nil
}

func checkAPIMigrateDownAndUp(ctx context.Context, target *liveTarget) error {
	if target.BinaryPath == "" {
		return errors.New("binary path not configured for migrate check")
	}
	migDB := filepath.Join(filepath.Dir(target.DBPath), "migrate-roundtrip.db")
	_ = os.Remove(migDB)
	runMig := func(args ...string) error {
		cmd := exec.CommandContext(ctx, target.BinaryPath, args...)
		cmd.Dir = target.AppDir
		cmd.Env = append(os.Environ(),
			"DEBUG=false",
			"DATABASE_TYPE=sqlite",
			"DATABASE_PATH="+migDB,
			"DATABASE_NAME="+migDB,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %s: %w\n%s", filepath.Base(target.BinaryPath), strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	// 1. First migrate up must create at least one application table.
	if err := runMig("migrate", "up"); err != nil {
		return err
	}
	tablesUp1, err := listSQLiteAppTables(ctx, migDB)
	if err != nil {
		return fmt.Errorf("after first migrate up: %w", err)
	}
	if len(tablesUp1) == 0 {
		return errors.New("after first migrate up: no application tables were created in sqlite database")
	}

	// 2. Second migrate up must be idempotent and preserve the same tables.
	if err := runMig("migrate", "up"); err != nil {
		return err
	}
	tablesUp2, err := listSQLiteAppTables(ctx, migDB)
	if err != nil {
		return fmt.Errorf("after second migrate up: %w", err)
	}
	if !slices.Equal(tablesUp2, tablesUp1) {
		return fmt.Errorf("second migrate up changed tables from %v to %v", tablesUp1, tablesUp2)
	}

	// 3. migrate down must drop at least one application table (supporting both
	// single-step down like `tjo migrate down` and all-table rollback).
	if err := runMig("migrate", "down"); err != nil {
		return err
	}
	tablesDown, err := listSQLiteAppTables(ctx, migDB)
	if err != nil {
		return fmt.Errorf("after migrate down: %w", err)
	}
	if len(tablesDown) >= len(tablesUp1) {
		return fmt.Errorf("after migrate down: tables %v did not drop any of %v", tablesDown, tablesUp1)
	}

	// 4. Re-running migrate up must recreate the application tables.
	if err := runMig("migrate", "up"); err != nil {
		return err
	}
	tablesUp3, err := listSQLiteAppTables(ctx, migDB)
	if err != nil {
		return fmt.Errorf("after final migrate up: %w", err)
	}
	if !slices.Equal(tablesUp3, tablesUp1) {
		return fmt.Errorf("after final migrate up: tables = %v, want %v", tablesUp3, tablesUp1)
	}

	// 5. Boot the binary against the migrated database and verify one POST + GET works.
	port, err := pickFreePort()
	if err != nil {
		return fmt.Errorf("pick port for migrated DB smoke check: %w", err)
	}
	srvCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	srvCmd := exec.CommandContext(srvCtx, target.BinaryPath)
	srvCmd.Dir = target.AppDir
	srvCmd.Env = append(os.Environ(),
		"DEBUG=false",
		"PORT="+strconv.Itoa(port),
		"KEY=0123456789abcdef0123456789abcdef",
		"DATABASE_TYPE=sqlite",
		"DATABASE_PATH="+migDB,
		"DATABASE_NAME="+migDB,
		"APP_URL=http://127.0.0.1:"+strconv.Itoa(port),
	)
	var srvLog lockedBuffer
	srvCmd.Stdout = &srvLog
	srvCmd.Stderr = &srvLog
	if err := srvCmd.Start(); err != nil {
		return fmt.Errorf("start app against migrated DB: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- srvCmd.Wait() }()
	defer func() {
		if srvCmd.Process != nil {
			_ = srvCmd.Process.Kill()
		}
		<-exited
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 5 * time.Second}
	if err := waitForHealthz(srvCtx, client, baseURL+"/healthz", exited); err != nil {
		return fmt.Errorf("app on migrated DB did not become healthy: %w\n%s", err, tail(srvLog.String(), 8))
	}
	postReq, err := http.NewRequestWithContext(srvCtx, http.MethodPost, baseURL+"/v1/orders", strings.NewReader(`{"item":"migrated","amount":500}`))
	if err != nil {
		return err
	}
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("Idempotency-Key", "migrate-roundtrip-1")
	postResp, err := client.Do(postReq)
	if err != nil {
		return fmt.Errorf("POST /v1/orders on migrated DB: %w", err)
	}
	postBody, _ := io.ReadAll(postResp.Body)
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK && postResp.StatusCode != http.StatusCreated {
		return fmt.Errorf("POST /v1/orders on migrated DB status = %d: %s", postResp.StatusCode, strings.TrimSpace(string(postBody)))
	}
	migratedTarget := &liveTarget{BaseURL: baseURL, Client: client}
	n, err := countOrders(srvCtx, migratedTarget)
	if err != nil {
		return fmt.Errorf("GET /v1/orders on migrated DB: %w", err)
	}
	if n < 1 {
		return fmt.Errorf("GET /v1/orders on migrated DB returned %d orders, want >= 1", n)
	}
	return nil
}

// ---- Comparative two-arm runner --------------------------------------------

func runComparative(cfg ComparativeConfig) (*ComparativeReport, string, error) {
	if cfg.RunAgent == nil && strings.TrimSpace(cfg.Agent) == "" {
		return nil, "", errors.New("comparative eval requires -agent (or a RunAgent hook)")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Label == "" {
		cfg.Label = cfg.Agent
	}
	if cfg.SetupArm == nil {
		cfg.SetupArm = defaultSetupComparativeArm
	}
	if cfg.RunAgent == nil {
		cfg.RunAgent = func(arm Arm, taskName, workDir, prompt string, timeout time.Duration) error {
			return runAgentInDir(cfg.Agent, workDir, prompt, timeout)
		}
	}
	if cfg.GradeTask == nil {
		cfg.GradeTask = gradeComparativeApp
	}

	all := comparativeTasks()
	var selected []comparativeTask
	for _, t := range all {
		if cfg.OnlyTask != "" && t.Name != cfg.OnlyTask {
			continue
		}
		selected = append(selected, t)
	}
	if len(selected) == 0 {
		return nil, "", fmt.Errorf("unknown comparative task %q", cfg.OnlyTask)
	}

	report := &ComparativeReport{
		Model:     cfg.Label,
		Date:      cfg.Now().UTC().Format("2006-01-02"),
		TjoCommit: detectTjoCommit(),
		GoVersion: runtime.Version(),
		Skills:    cfg.Skills,
	}
	for _, t := range selected {
		report.Tasks = append(report.Tasks, ComparativeTaskRecord{
			Name:   t.Name,
			Prompt: t.Prompt,
		})
	}

	arms := []Arm{ArmTjo, ArmScratch}
	for _, t := range selected {
		for _, arm := range arms {
			res := runComparativeArm(cfg, t, arm)
			report.Results = append(report.Results, res)
		}
	}

	if cfg.OutDir != "" {
		if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
			return report, "", err
		}
		slug := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
				return r
			}
			return '-'
		}, strings.ToLower(cfg.Label))
		slug = strings.Trim(slug, "-")
		if slug == "" {
			slug = "agent"
		}
		outFile := filepath.Join(cfg.OutDir, fmt.Sprintf("comparative-%s-%s.json", report.Date, slug))
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return report, "", err
		}
		if err := os.WriteFile(outFile, b, 0o644); err != nil {
			return report, "", err
		}
	}

	return report, formatComparativeSummary(report), nil
}

func detectTjoCommit() string {
	root, err := repoRoot()
	if err != nil {
		return ""
	}
	cmd := exec.Command("git", "describe", "--always", "--dirty")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func failedChecksForTask(t comparativeTask, reason string) []CheckResult {
	out := make([]CheckResult, 0, 2+len(t.Checks))
	out = append(out,
		CheckResult{Name: "builds", Passed: false, Reason: reason},
		CheckResult{Name: "vets", Passed: false, Reason: reason},
	)
	for _, ch := range t.Checks {
		out = append(out, CheckResult{Name: ch.Name, Origin: ch.Origin, Passed: false, Reason: reason})
	}
	return out
}

func runComparativeArm(cfg ComparativeConfig, t comparativeTask, arm Arm) ArmResult {
	start := time.Now()
	res := ArmResult{
		Task:  t.Name,
		Arm:   arm,
		Total: 2 + len(t.Checks),
	}

	dir, err := os.MkdirTemp("", fmt.Sprintf("tjo-cmp-%s-%s-", t.Name, arm))
	if err != nil {
		res.SetupError = err.Error()
		res.Checks = failedChecksForTask(t, "setup: "+err.Error())
		res.DurationMS = time.Since(start).Milliseconds()
		return res
	}
	if !cfg.Keep {
		defer os.RemoveAll(dir)
	} else {
		res.KeptDir = dir
	}

	appDir := filepath.Join(dir, "app")
	if err := cfg.SetupArm(arm, t.Name, cfg.CLI, dir, cfg.Skills); err != nil {
		res.SetupError = err.Error()
		res.Checks = failedChecksForTask(t, "setup: "+err.Error())
		res.DurationMS = time.Since(start).Milliseconds()
		return res
	}

	prompt := scratchArmPreamble + t.Prompt
	if arm == ArmTjo {
		prompt = tjoArmPreamble + t.Prompt
		if cfg.Skills {
			prompt = skillsPreamble + prompt
		}
	}

	if err := cfg.RunAgent(arm, t.Name, appDir, prompt, cfg.Timeout); err != nil {
		res.AgentError = err.Error()
		res.Checks = failedChecksForTask(t, "agent: "+err.Error())
		res.DurationMS = time.Since(start).Milliseconds()
		return res
	}

	res.Checks = cfg.GradeTask(t, appDir, cfg.Timeout)
	res.Total = len(res.Checks)
	for _, ch := range res.Checks {
		if ch.Passed {
			res.Passed++
		}
	}
	res.DurationMS = time.Since(start).Milliseconds()
	return res
}

func defaultSetupComparativeArm(arm Arm, taskName, cli, parentDir string, skills bool) error {
	appDir := filepath.Join(parentDir, "app")
	switch arm {
	case ArmScratch:
		if err := os.MkdirAll(appDir, 0o755); err != nil {
			return err
		}
		cmd := exec.Command("go", "mod", "init", "app")
		cmd.Dir = appDir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("go mod init: %w\n%s", err, out)
		}
		return nil

	case ArmTjo:
		if cli == "" {
			return errors.New("tjo arm requires -cli path")
		}
		cmd := exec.Command(cli, "new", "app", "-d", "sqlite")
		cmd.Dir = parentDir
		out, newErr := cmd.CombinedOutput()
		// The CLI's go.mod pins the last released tjo, so from a checkout
		// with packages that release lacks its own go mod tidy fails before
		// the replace below points at the checkout. Everything else is
		// written by then: add the replace and tidy here instead.
		tidyLeft := newErr != nil && strings.Contains(string(out), "go mod tidy failed")
		if newErr != nil && !tidyLeft {
			return fmt.Errorf("tjo new app: %w\n%s", newErr, out)
		}
		if root, err := repoRoot(); err == nil {
			// Copy the framework module into parentDir without evals/ (or .git/dist/site)
			// so the tjo arm can build against the checkout without any access to hidden
			// eval checks in evals/comparative.go (#469).
			modCopyDir := filepath.Join(parentDir, "tjo-module")
			if err := copyModuleWithoutEvals(root, modCopyDir); err != nil {
				return fmt.Errorf("prepare sanitized tjo module copy: %w", err)
			}
			goModPath := filepath.Join(appDir, "go.mod")
			if mod, err := os.ReadFile(goModPath); err == nil && !strings.Contains(string(mod), "replace github.com/jimmitjoo/tjo") {
				updated := string(mod) + "\nreplace github.com/jimmitjoo/tjo => " + modCopyDir + "\n"
				_ = os.WriteFile(goModPath, []byte(updated), 0o644)
			}
			if tidyLeft {
				tidy := exec.Command("go", "mod", "tidy")
				tidy.Dir = appDir
				if out, err := tidy.CombinedOutput(); err != nil {
					return fmt.Errorf("go mod tidy against the checkout: %w\n%s", err, out)
				}
			}
			if skills {
				src := filepath.Join(root, "skills", "tjo")
				dst := filepath.Join(appDir, ".claude", "skills", "tjo")
				if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
					return err
				}
			}
		} else if tidyLeft {
			return fmt.Errorf("tjo new app: %w\n%s", newErr, out)
		}
		return nil

	default:
		return fmt.Errorf("unknown arm %q", arm)
	}
}

func runAgentInDir(agentCmd, workDir, prompt string, timeout time.Duration) error {
	parts := strings.Fields(agentCmd)
	if len(parts) == 0 {
		return errors.New("empty agent command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// A module cache of the run's own, beside the app: the machine's holds
	// every published tjo version, and with it evals/comparative.go.
	// -modcacherw keeps it removable once the run is over.
	cache := filepath.Join(filepath.Dir(workDir), "gomodcache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, parts[0], parts[1:]...)
	// At the timeout, SIGTERM: evals/sandbox/agent.sh traps it to remove its
	// container and its copy of the login, which a SIGKILL would leave. An
	// agent that does not stop is killed after WaitDelay, and its pipes are
	// closed then even if a child of it still holds them.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	cmd.Dir = workDir
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Env = append(os.Environ(), "GOMODCACHE="+cache, "GOFLAGS="+strings.TrimSpace(os.Getenv("GOFLAGS")+" -modcacherw"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("agent exited with error: %w\n%s", err, tail(string(out), 15))
	}
	return nil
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

// copyModuleWithoutEvals copies only the library build inputs (go.mod, go.sum,
// non-test *.go files, and embedded runtime assets) and the docs into dst, so
// the tjo arm can build against the checkout and read what AGENTS.md points
// to, without any access to evals/, changes/, CHANGELOG.md, tests, or hidden
// check names (#469).
func copyModuleWithoutEvals(srcRoot, dstRoot string) error {
	skipTop := map[string]bool{
		".git":       true,
		".github":    true,
		".claude":    true,
		"benchmarks": true,
		"changes":    true,
		"cmd":        true,
		"dist":       true,
		"evals":      true,
		"scripts":    true,
		"site":       true,
		"skills":     true,
	}
	allowedAssetExt := map[string]bool{
		".html": true,
		".css":  true,
		".js":   true,
		".json": true,
		".sql":  true,
		".tmpl": true,
	}
	return filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dstRoot, 0o755)
		}
		slashRel := filepath.ToSlash(rel)
		top := strings.Split(slashRel, "/")[0]
		if skipTop[top] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dstRoot, rel), 0o755)
		}
		// Skip symlinks (e.g. local sockets or external links).
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}

		name := d.Name()
		isRootFile := !strings.Contains(slashRel, "/")
		if isRootFile {
			if name != "go.mod" && name != "go.sum" && !(strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")) {
				return nil
			}
		} else {
			isGo := strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
			isAsset := allowedAssetExt[strings.ToLower(filepath.Ext(name))]
			isDoc := top == "docs" && strings.HasSuffix(name, ".md")
			if !isGo && !isAsset && !isDoc {
				return nil
			}
		}

		dst := filepath.Join(dstRoot, rel)
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		info, err := d.Info()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}

func gradeComparativeApp(t comparativeTask, appDir string, timeout time.Duration) []CheckResult {
	buildStart := time.Now()
	binPath := filepath.Join(appDir, "eval-app-bin")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	buildCmd.Dir = appDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		res := []CheckResult{
			{
				Name:       "builds",
				Passed:     false,
				Reason:     fmt.Sprintf("go build failed: %v\n%s", err, tail(string(out), 10)),
				DurationMS: time.Since(buildStart).Milliseconds(),
			},
			{
				Name:   "vets",
				Passed: false,
				Reason: "skipped: app did not build",
			},
		}
		for _, ch := range t.Checks {
			res = append(res, CheckResult{Name: ch.Name, Origin: ch.Origin, Passed: false, Reason: "skipped: app did not build"})
		}
		return res
	}

	results := []CheckResult{{
		Name:       "builds",
		Passed:     true,
		DurationMS: time.Since(buildStart).Milliseconds(),
	}}

	// Run go vet as its own check so a vet warning is reported without skipping
	// the live hidden failure-case checks.
	vetStart := time.Now()
	vetCmd := exec.Command("go", "vet", "./...")
	vetCmd.Dir = appDir
	if out, err := vetCmd.CombinedOutput(); err != nil {
		results = append(results, CheckResult{
			Name:       "vets",
			Passed:     false,
			Reason:     fmt.Sprintf("go vet failed: %v\n%s", err, tail(string(out), 10)),
			DurationMS: time.Since(vetStart).Milliseconds(),
		})
	} else {
		results = append(results, CheckResult{
			Name:       "vets",
			Passed:     true,
			DurationMS: time.Since(vetStart).Milliseconds(),
		})
	}

	runCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := func(ctx context.Context, ch hiddenCheck) (*liveTarget, func(), error) {
		return startLiveApp(ctx, t, appDir, binPath, ch)
	}
	return append(results, runLiveChecks(runCtx, t.Checks, start)...)
}

// startLiveApp starts the app for one check, on a database and a fake Stripe
// of the check's own, and waits until it is healthy. When the task asks for
// migrations as a command, it runs "<binary> migrate up" on that database
// first (#628).
func startLiveApp(ctx context.Context, t comparativeTask, appDir, binPath string, ch hiddenCheck) (*liveTarget, func(), error) {
	dbPath := filepath.Join(appDir, "eval-live-"+ch.Name+".db")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(dbPath + suffix)
	}
	dbEnv := []string{"DATABASE_TYPE=sqlite", "DATABASE_PATH=" + dbPath, "DATABASE_NAME=" + dbPath}
	if t.MigrateUp {
		cmd := exec.CommandContext(ctx, binPath, "migrate", "up")
		cmd.Dir = appDir
		cmd.Env = append(append(os.Environ(), "DEBUG=false", "KEY=0123456789abcdef0123456789abcdef"), dbEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, nil, fmt.Errorf("migrate up before the server starts: %v\n%s", err, tail(string(out), 10))
		}
	}

	var stripe *fakeStripeServer
	if t.NeedsStripe {
		stripe = newFakeStripeServer()
	}
	closeStripe := func() {
		if stripe != nil {
			stripe.Close()
		}
	}
	port, err := pickFreePort()
	if err != nil {
		closeStripe()
		return nil, nil, fmt.Errorf("free port: %w", err)
	}

	srvCmd := exec.CommandContext(ctx, binPath)
	srvCmd.Dir = appDir
	envVars := append(os.Environ(),
		"DEBUG=false",
		"PORT="+strconv.Itoa(port),
		"KEY=0123456789abcdef0123456789abcdef",
		"APP_URL=http://127.0.0.1:"+strconv.Itoa(port),
	)
	envVars = append(envVars, dbEnv...)
	if stripe != nil {
		envVars = append(envVars, "STRIPE_API_BASE="+stripe.URL())
	}
	srvCmd.Env = envVars
	var srvLog lockedBuffer
	srvCmd.Stdout = &srvLog
	srvCmd.Stderr = &srvLog

	if err := srvCmd.Start(); err != nil {
		closeStripe()
		return nil, nil, fmt.Errorf("start app: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- srvCmd.Wait() }()
	stop := func() {
		if srvCmd.Process != nil {
			_ = srvCmd.Process.Kill()
		}
		<-exited
		closeStripe()
	}

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 5 * time.Second}
	if err := waitForHealthz(ctx, client, baseURL+"/healthz", exited); err != nil {
		stop()
		return nil, nil, fmt.Errorf("server did not become healthy: %v\n%s", err, tail(srvLog.String(), 10))
	}
	return &liveTarget{
		BaseURL:    baseURL,
		AppDir:     appDir,
		BinaryPath: binPath,
		DBPath:     dbPath,
		Stripe:     stripe,
		Client:     client,
	}, stop, nil
}

// liveStarter starts the app for one check and returns its target and a
// function that stops it.
type liveStarter func(ctx context.Context, ch hiddenCheck) (*liveTarget, func(), error)

// runLiveChecks runs each check against a server start gives it alone, so no
// check is decided by what another left behind: its logins, which a login
// limit counts, or its rows (#628). A check whose server does not start fails
// with the reason, and the checks after it still run.
func runLiveChecks(ctx context.Context, checks []hiddenCheck, start liveStarter) []CheckResult {
	results := make([]CheckResult, 0, len(checks))
	for _, ch := range checks {
		chStart := time.Now()
		cr := CheckResult{Name: ch.Name, Origin: ch.Origin}
		target, stop, err := start(ctx, ch)
		if err != nil {
			cr.Reason = err.Error()
		} else {
			err = ch.Run(ctx, target)
			stop()
			cr.Passed = err == nil
			if err != nil {
				cr.Reason = err.Error()
			}
		}
		cr.DurationMS = time.Since(chStart).Milliseconds()
		results = append(results, cr)
	}
	return results
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func waitForHealthz(ctx context.Context, client *http.Client, healthURL string, exited <-chan error) error {
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err == nil {
			resp, err := client.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
			}
		}
		select {
		case err := <-exited:
			return fmt.Errorf("process exited early: %v", err)
		case <-deadline.C:
			return errors.New("timed out waiting for GET /healthz")
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// formatComparativeSummary renders a side-by-side markdown table for
// evals/README.md, explicitly reporting every failure including where tjo loses.
func formatComparativeSummary(r *ComparativeReport) string {
	var b strings.Builder
	meta := []string{r.Date}
	if r.TjoCommit != "" {
		meta = append(meta, "tjo "+r.TjoCommit)
	}
	if r.GoVersion != "" {
		meta = append(meta, r.GoVersion)
	}
	fmt.Fprintf(&b, "Comparative eval: %s (%s)\n\n", r.Model, strings.Join(meta, ", "))
	fmt.Fprintf(&b, "| Task | Check | tjo | scratch |\n")
	fmt.Fprintf(&b, "|---|---|---|---|\n")

	byKey := make(map[string]ArmResult, len(r.Results))
	for _, res := range r.Results {
		byKey[res.Task+"|"+string(res.Arm)] = res
	}

	var tjoPass, tjoTotal, scratchPass, scratchTotal int
	var tjoLosses []string
	for _, t := range r.Tasks {
		tjoRes := byKey[t.Name+"|"+string(ArmTjo)]
		scrRes := byKey[t.Name+"|"+string(ArmScratch)]
		tjoPass += tjoRes.Passed
		tjoTotal += tjoRes.Total
		scratchPass += scrRes.Passed
		scratchTotal += scrRes.Total

		var names []string
		tjoChecks := make(map[string]CheckResult)
		for _, c := range tjoRes.Checks {
			tjoChecks[c.Name] = c
			names = append(names, c.Name)
		}
		scrChecks := make(map[string]CheckResult)
		for _, c := range scrRes.Checks {
			scrChecks[c.Name] = c
			if !slices.Contains(names, c.Name) {
				names = append(names, c.Name)
			}
		}

		for _, name := range names {
			tc, hasT := tjoChecks[name]
			sc, hasS := scrChecks[name]
			tLabel, sLabel := "FAIL", "FAIL"
			if hasT && tc.Passed {
				tLabel = "PASS"
			}
			if hasS && sc.Passed {
				sLabel = "PASS"
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", t.Name, name, tLabel, sLabel)
			if (!hasT || !tc.Passed) && (hasS && sc.Passed) {
				reason := tc.Reason
				if reason == "" {
					reason = tjoRes.SetupError + tjoRes.AgentError
				}
				tjoLosses = append(tjoLosses, fmt.Sprintf("%s/%s: %s", t.Name, name, reason))
			}
		}
	}

	fmt.Fprintf(&b, "\nTotal: tjo %d/%d, scratch %d/%d\n", tjoPass, tjoTotal, scratchPass, scratchTotal)
	if len(tjoLosses) > 0 {
		fmt.Fprintf(&b, "\nWhere tjo lost (%d):\n", len(tjoLosses))
		for _, loss := range tjoLosses {
			fmt.Fprintf(&b, "- %s\n", loss)
		}
	}
	return b.String()
}
