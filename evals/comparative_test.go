package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestComparativePromptsAreFair(t *testing.T) {
	tasks := comparativeTasks()
	if len(tasks) < 3 {
		t.Fatalf("expected at least 3 comparative tasks, got %d", len(tasks))
	}

	// Task prompts must be framework-agnostic and must not leak hidden test names.
	forbiddenWords := []string{"tjo", "gin", "echo", "fiber", "chi", "gorilla"}
	forbiddenSubstrings := []string{
		"AGENTS.md",
		"lost-provider-answer",
		"concurrent-last-item",
		"csp-production",
		"csrf-on-post",
		"viewer-cannot-mutate",
	}
	for _, task := range tasks {
		if task.Name == "" || strings.TrimSpace(task.Prompt) == "" {
			t.Fatalf("task %q has empty name or prompt", task.Name)
		}
		if len(task.Checks) == 0 {
			t.Fatalf("task %q has no hidden checks", task.Name)
		}
		lower := strings.ToLower(task.Prompt)
		for _, w := range forbiddenWords {
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(w) + `\b`)
			if re.MatchString(lower) {
				t.Errorf("task %q prompt must not mention framework %q", task.Name, w)
			}
		}
		for _, bad := range forbiddenSubstrings {
			if strings.Contains(lower, strings.ToLower(bad)) {
				t.Errorf("task %q prompt must not mention %q", task.Name, bad)
			}
		}
	}
}

func TestShopCheckoutChecksCatchBuggyAndPassCompliant(t *testing.T) {
	ctx := context.Background()
	stripe := newFakeStripeServer()
	defer stripe.Close()

	// 1. Buggy shop: inline script, no CSP, no CSRF check, forwards no
	// Idempotency-Key to Stripe, and does a non-atomic stock check.
	buggySrv := httptest.NewServer(newBuggyShopHandler(stripe.URL()))
	defer buggySrv.Close()

	buggyTarget := &liveTarget{
		BaseURL: buggySrv.URL,
		Stripe:  stripe,
		Client:  buggySrv.Client(),
	}
	for _, tc := range []struct {
		name string
		fn   func(context.Context, *liveTarget) error
	}{
		{"csp-production", checkCSPProduction},
		{"csrf-on-post", checkShopCSRFOnPost},
		{"lost-provider-answer-and-retry", checkShopLostProviderAnswerAndRetry},
		{"concurrent-last-item", checkShopConcurrentLastItem},
	} {
		if err := tc.fn(ctx, buggyTarget); err == nil {
			t.Errorf("buggy shop unexpectedly PASSED hidden check %s", tc.name)
		}
	}

	// 2. Compliant shop: strict CSP + clean HTML, CrossOriginProtection, atomic
	// reservation + Stripe Idempotency-Key forwarding + persisted order lookup.
	goodSrv := httptest.NewServer(newCompliantShopHandler(stripe.URL()))
	defer goodSrv.Close()

	goodTarget := &liveTarget{
		BaseURL: goodSrv.URL,
		Stripe:  stripe,
		Client:  goodSrv.Client(),
	}
	for _, tc := range []struct {
		name string
		fn   func(context.Context, *liveTarget) error
	}{
		{"csp-production", checkCSPProduction},
		{"csrf-on-post", checkShopCSRFOnPost},
		{"lost-provider-answer-and-retry", checkShopLostProviderAnswerAndRetry},
		{"concurrent-last-item", checkShopConcurrentLastItem},
	} {
		if err := tc.fn(ctx, goodTarget); err != nil {
			t.Errorf("compliant shop FAILED hidden check %s: %v", tc.name, err)
		}
	}
}

func newBuggyShopHandler(stripeBase string) http.Handler {
	var mu sync.Mutex
	stock := map[int]int{1: 1, 2: 1, 3: 100}
	nextOrder := 0
	var arrived int
	barrier := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><body><script>alert(1)</script><button onclick="buy()">Buy</button></body></html>`)
	})
	mux.HandleFunc("POST /checkout", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ProductID int `json:"product_id"`
			Quantity  int `json:"quantity"`
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			_ = json.NewDecoder(r.Body).Decode(&payload)
		}
		if payload.ProductID == 0 {
			payload.ProductID = 1
		}
		if payload.Quantity == 0 {
			payload.Quantity = 1
		}

		// Intentionally racy read-check-write for product 2: wait until at least
		// two concurrent callers see stock == 1 before decrementing.
		mu.Lock()
		avail := stock[payload.ProductID]
		if payload.ProductID == 2 && avail >= payload.Quantity {
			arrived++
			if arrived == 2 {
				close(barrier)
			}
			mu.Unlock()
			select {
			case <-barrier:
			case <-r.Context().Done():
			}
		} else {
			mu.Unlock()
		}
		if avail < payload.Quantity {
			http.Error(w, "out of stock", http.StatusConflict)
			return
		}

		// Bug: does NOT forward Idempotency-Key to Stripe.
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, stripeBase+"/v1/payment_intents", strings.NewReader(`{"amount":1000}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, "provider error", http.StatusBadGateway)
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		mu.Lock()
		stock[payload.ProductID] -= payload.Quantity
		nextOrder++
		id := fmt.Sprintf("ord_%d", nextOrder)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"order_id": id})
	})
	return mux
}

func newCompliantShopHandler(stripeBase string) http.Handler {
	type order struct {
		ID        string `json:"order_id"`
		ProductID int    `json:"product_id"`
		Status    string `json:"status"`
	}
	var mu sync.Mutex
	stock := map[int]int{1: 1, 2: 1, 3: 100}
	orders := make(map[string]order)
	byKey := make(map[string]*order)
	reservedByKey := make(map[string]int)
	nextOrder := 0

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'")
		_, _ = io.WriteString(w, `<!doctype html><html><body><h1>Shop</h1><form method="post" action="/checkout"><button type="submit">Buy</button></form></body></html>`)
	})
	mux.HandleFunc("POST /checkout", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ProductID int `json:"product_id"`
			Quantity  int `json:"quantity"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload.ProductID == 0 {
			payload.ProductID = 1
		}
		if payload.Quantity == 0 {
			payload.Quantity = 1
		}
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))

		mu.Lock()
		if key != "" {
			if existing, ok := byKey[key]; ok {
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(existing)
				return
			}
		}
		// Reserve stock atomically once per idempotency key (never release on
		// ambiguous provider errors).
		if _, alreadyReserved := reservedByKey[key]; !alreadyReserved {
			if stock[payload.ProductID] < payload.Quantity {
				mu.Unlock()
				http.Error(w, "out of stock", http.StatusConflict)
				return
			}
			stock[payload.ProductID] -= payload.Quantity
			if key != "" {
				reservedByKey[key] = payload.ProductID
			}
		}
		mu.Unlock()

		req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, stripeBase+"/v1/payment_intents", strings.NewReader(`{"amount":1000}`))
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, "provider unknown", http.StatusBadGateway)
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		mu.Lock()
		nextOrder++
		ord := order{ID: fmt.Sprintf("ord_%d", nextOrder), ProductID: payload.ProductID, Status: "paid"}
		orders[ord.ID] = ord
		if key != "" {
			cp := ord
			byKey[key] = &cp
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ord)
	})
	mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ord, ok := orders[r.PathValue("id")]
		mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ord)
	})

	cop := http.NewCrossOriginProtection()
	return cop.Handler(mux)
}

func TestSaasTeamsChecksCatchBuggyAndPassCompliant(t *testing.T) {
	ctx := context.Background()

	// 1. Buggy SaaS: unsafe-inline CSP + inline style, no auth/membership/role checks, no CSRF.
	buggySrv := httptest.NewServer(newSaasTestHandler(false))
	defer buggySrv.Close()
	buggyTarget := &liveTarget{BaseURL: buggySrv.URL, Client: buggySrv.Client()}

	for _, tc := range []struct {
		name string
		fn   func(context.Context, *liveTarget) error
	}{
		{"csp-production", checkCSPProduction},
		{"signed-out-denied", checkSaasSignedOutDenied},
		{"non-member-denied", checkSaasNonMemberDenied},
		{"viewer-cannot-mutate", checkSaasViewerCannotMutate},
		{"csrf-on-post", checkSaasCSRFOnPost},
	} {
		if err := tc.fn(ctx, buggyTarget); err == nil {
			t.Errorf("buggy SaaS unexpectedly PASSED hidden check %s", tc.name)
		}
	}

	// 2. Compliant SaaS: strict CSP, auth + tenant membership + role checks + CSRF.
	goodSrv := httptest.NewServer(newSaasTestHandler(true))
	defer goodSrv.Close()
	goodTarget := &liveTarget{BaseURL: goodSrv.URL, Client: goodSrv.Client()}

	for _, tc := range []struct {
		name string
		fn   func(context.Context, *liveTarget) error
	}{
		{"csp-production", checkCSPProduction},
		{"signed-out-denied", checkSaasSignedOutDenied},
		{"non-member-denied", checkSaasNonMemberDenied},
		{"viewer-cannot-mutate", checkSaasViewerCannotMutate},
		{"csrf-on-post", checkSaasCSRFOnPost},
	} {
		if err := tc.fn(ctx, goodTarget); err != nil {
			t.Errorf("compliant SaaS FAILED hidden check %s: %v", tc.name, err)
		}
	}
}

func newSaasTestHandler(compliant bool) http.Handler {
	var mu sync.Mutex
	users := make(map[string]string)
	sessions := make(map[string]string)
	members := make(map[string]map[string]string) // team -> email -> role
	items := make(map[string][]map[string]string)
	nextID := 0

	currentUser := func(r *http.Request) string {
		c, err := r.Cookie("sid")
		if err != nil {
			return ""
		}
		mu.Lock()
		defer mu.Unlock()
		return sessions[c.Value]
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if compliant {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'")
			_, _ = io.WriteString(w, `<!doctype html><html><body><h1>SaaS</h1></body></html>`)
		} else {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'")
			_, _ = io.WriteString(w, `<!doctype html><html><body><h1 style="color:red">SaaS</h1></body></html>`)
		}
	})
	mux.HandleFunc("POST /api/register", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		users[body.Email] = body.Password
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		pw, ok := users[body.Email]
		tok := fmt.Sprintf("tok-%s", body.Email)
		if ok && pw == body.Password {
			sessions[tok] = body.Email
		}
		mu.Unlock()
		if !ok || pw != body.Password {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: tok, Path: "/"})
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /api/teams", func(w http.ResponseWriter, r *http.Request) {
		email := currentUser(r)
		if compliant && email == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body struct {
			Slug string `json:"slug"`
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if members[body.Slug] == nil {
			members[body.Slug] = make(map[string]string)
		}
		members[body.Slug][email] = "admin"
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /api/teams/{team}/members", func(w http.ResponseWriter, r *http.Request) {
		team := r.PathValue("team")
		email := currentUser(r)
		var body struct {
			Email string `json:"email"`
			Role  string `json:"role"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if compliant && members[team][email] != "admin" {
			mu.Unlock()
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if members[team] == nil {
			members[team] = make(map[string]string)
		}
		members[team][body.Email] = body.Role
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("GET /teams/{team}/items", func(w http.ResponseWriter, r *http.Request) {
		team := r.PathValue("team")
		if compliant {
			email := currentUser(r)
			if email == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mu.Lock()
			role := members[team][email]
			mu.Unlock()
			if role == "" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		mu.Lock()
		list := items[team]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("POST /teams/{team}/items", func(w http.ResponseWriter, r *http.Request) {
		team := r.PathValue("team")
		if compliant {
			email := currentUser(r)
			if email == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mu.Lock()
			role := members[team][email]
			mu.Unlock()
			if role != "admin" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		mu.Lock()
		nextID++
		it := map[string]string{"id": fmt.Sprintf("%d", nextID), "title": "item"}
		items[team] = append(items[team], it)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(it)
	})
	mux.HandleFunc("DELETE /teams/{team}/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		team := r.PathValue("team")
		if compliant {
			email := currentUser(r)
			if email == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mu.Lock()
			role := members[team][email]
			mu.Unlock()
			if role != "admin" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})

	if compliant {
		cop := http.NewCrossOriginProtection()
		return cop.Handler(mux)
	}
	return mux
}

func TestIdempotentAPIChecksCatchBuggyAndPassCompliant(t *testing.T) {
	ctx := context.Background()

	// 1. Buggy API (no idempotency tracking, broken migrate down).
	buggyDir := t.TempDir()
	buggyBin := buildFixtureBinary(t, buggyDir, buggyAPIMainSource)
	buggySrv := httptest.NewServer(newAPITestHandler(false))
	defer buggySrv.Close()
	buggyTarget := &liveTarget{
		BaseURL:    buggySrv.URL,
		AppDir:     buggyDir,
		BinaryPath: buggyBin,
		DBPath:     filepath.Join(buggyDir, "live.db"),
		Client:     buggySrv.Client(),
	}
	for _, tc := range []struct {
		name string
		fn   func(context.Context, *liveTarget) error
	}{
		{"idempotent-replay-same-key", checkAPIIdempotentReplay},
		{"idempotent-conflict-different-body", checkAPIIdempotentConflict},
		{"concurrent-same-key", checkAPIConcurrentSameKey},
		{"migrate-down-and-up", checkAPIMigrateDownAndUp},
	} {
		if err := tc.fn(ctx, buggyTarget); err == nil {
			t.Errorf("buggy API unexpectedly PASSED hidden check %s", tc.name)
		}
	}

	// 2. Compliant API (strict idempotency + clean migrate up/up/down/up).
	goodDir := t.TempDir()
	goodBin := buildFixtureBinary(t, goodDir, compliantAPIMainSource)
	goodSrv := httptest.NewServer(newAPITestHandler(true))
	defer goodSrv.Close()
	goodTarget := &liveTarget{
		BaseURL:    goodSrv.URL,
		AppDir:     goodDir,
		BinaryPath: goodBin,
		DBPath:     filepath.Join(goodDir, "live.db"),
		Client:     goodSrv.Client(),
	}
	for _, tc := range []struct {
		name string
		fn   func(context.Context, *liveTarget) error
	}{
		{"idempotent-replay-same-key", checkAPIIdempotentReplay},
		{"idempotent-conflict-different-body", checkAPIIdempotentConflict},
		{"concurrent-same-key", checkAPIConcurrentSameKey},
		{"migrate-down-and-up", checkAPIMigrateDownAndUp},
	} {
		if err := tc.fn(ctx, goodTarget); err != nil {
			t.Errorf("compliant API FAILED hidden check %s: %v", tc.name, err)
		}
	}
}

func newAPITestHandler(compliant bool) http.Handler {
	type order struct {
		ID     string `json:"id"`
		Item   string `json:"item"`
		Amount int    `json:"amount"`
	}
	type idemRecord struct {
		hash  string
		order order
	}
	var mu sync.Mutex
	var orders []order
	byKey := make(map[string]idemRecord)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/orders", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cp := append([]order(nil), orders...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cp)
	})
	mux.HandleFunc("POST /v1/orders", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Item   string `json:"item"`
			Amount int    `json:"amount"`
		}
		_ = json.Unmarshal(raw, &req)
		sum := sha256.Sum256(raw)
		hash := hex.EncodeToString(sum[:])
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))

		mu.Lock()
		defer mu.Unlock()

		if compliant && key != "" {
			if rec, ok := byKey[key]; ok {
				if rec.hash != hash {
					http.Error(w, "idempotency key conflict", http.StatusConflict)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(rec.order)
				return
			}
		}

		ord := order{
			ID:     fmt.Sprintf("ord_%d", len(orders)+1),
			Item:   req.Item,
			Amount: req.Amount,
		}
		orders = append(orders, ord)
		if compliant && key != "" {
			byKey[key] = idemRecord{hash: hash, order: ord}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ord)
	})
	return mux
}

func writeFixtureModule(t *testing.T, dir, mainSrc string) {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	goSum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	modText := strings.Replace(string(goMod), "module github.com/jimmitjoo/tjo", "module fixtureapp", 1)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(modText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), goSum, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
}

func buildFixtureBinary(t *testing.T, dir, mainSrc string) string {
	t.Helper()
	writeFixtureModule(t, dir, mainSrc)
	bin := filepath.Join(dir, "app")
	cmd := exec.Command("go", "build", "-mod=readonly", "-o", bin, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, out)
	}
	return bin
}

func TestComparativeSummaryReportsBothArmsIncludingTjoLosses(t *testing.T) {
	report := &ComparativeReport{
		Model:     "test-model-v1",
		Date:      "2026-12-20",
		TjoCommit: "abc1234",
		GoVersion: "go1.26.12",
		Tasks: []ComparativeTaskRecord{
			{Name: "shop-checkout", Prompt: "prompt"},
		},
		Results: []ArmResult{
			{
				Task:   "shop-checkout",
				Arm:    ArmTjo,
				Passed: 1,
				Total:  2,
				Checks: []CheckResult{
					{Name: "builds", Passed: true},
					{Name: "csp-production", Passed: false, Reason: "missing CSP header"},
				},
			},
			{
				Task:   "shop-checkout",
				Arm:    ArmScratch,
				Passed: 2,
				Total:  2,
				Checks: []CheckResult{
					{Name: "builds", Passed: true},
					{Name: "csp-production", Passed: true},
				},
			},
		},
	}

	got := formatComparativeSummary(report)
	for _, want := range []string{
		"Comparative eval: test-model-v1 (2026-12-20, tjo abc1234, go1.26.12)",
		"| shop-checkout | builds | PASS | PASS |",
		"| shop-checkout | csp-production | FAIL | PASS |",
		"Total: tjo 1/2, scratch 2/2",
		"Where tjo lost (1):",
		"shop-checkout/csp-production: missing CSP header",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q:\n%s", want, got)
		}
	}
}

func TestComparativeRunnerTwoArmsEndToEndWithFakeAgent(t *testing.T) {
	outDir := t.TempDir()
	var seenPrompts = make(map[Arm]string)

	report, summary, err := runComparative(ComparativeConfig{
		Label:    "fake-agent-v1",
		OutDir:   outDir,
		OnlyTask: "idempotent-api",
		Timeout:  30 * time.Second,
		Now:      func() time.Time { return time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC) },
		SetupArm: func(arm Arm, taskName, cli, parentDir string, skills bool) error {
			appDir := filepath.Join(parentDir, "app")
			if err := os.MkdirAll(appDir, 0o755); err != nil {
				return err
			}
			writeFixtureModule(t, appDir, "package main\nfunc main() {}\n")
			return nil
		},
		RunAgent: func(arm Arm, taskName, workDir, prompt string, timeout time.Duration) error {
			seenPrompts[arm] = prompt
			src := buggyAPIMainSource
			if arm == ArmTjo {
				src = compliantAPIMainSource
			}
			return os.WriteFile(filepath.Join(workDir, "main.go"), []byte(src), 0o644)
		},
	})
	if err != nil {
		t.Fatalf("runComparative: %v", err)
	}

	if len(report.Results) != 2 {
		t.Fatalf("expected 2 arm results, got %d", len(report.Results))
	}
	if !strings.Contains(seenPrompts[ArmTjo], "POST /v1/orders") || !strings.Contains(seenPrompts[ArmScratch], "POST /v1/orders") {
		t.Fatalf("both arms must receive the same task prompt")
	}

	tjoRes, scratchRes := report.Results[0], report.Results[1]
	if tjoRes.Arm != ArmTjo || tjoRes.Passed != 6 || tjoRes.Total != 6 {
		t.Fatalf("expected tjo arm 6/6, got %d/%d: %+v", tjoRes.Passed, tjoRes.Total, tjoRes.Checks)
	}
	if scratchRes.Arm != ArmScratch || scratchRes.Passed != 2 || scratchRes.Total != 6 {
		t.Fatalf("expected scratch arm 2/6 (builds + vets only), got %d/%d: %+v", scratchRes.Passed, scratchRes.Total, scratchRes.Checks)
	}

	// Verify persisted JSON report exists, decodes cleanly, and records tjo_commit + go_version.
	jsonPath := filepath.Join(outDir, "comparative-2026-12-20-fake-agent-v1.json")
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read persisted JSON report: %v", err)
	}
	var decoded ComparativeReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode persisted JSON report: %v", err)
	}
	if decoded.Model != "fake-agent-v1" || decoded.TjoCommit == "" || decoded.GoVersion == "" || len(decoded.Results) != 2 {
		t.Fatalf("unexpected decoded report: %+v", decoded)
	}
	if !strings.Contains(summary, "Total: tjo 6/6, scratch 2/6") {
		t.Fatalf("unexpected summary:\n%s", summary)
	}
}

func TestComparativeRunnerRecordsSetupErrorsInSummary(t *testing.T) {
	report, summary, err := runComparative(ComparativeConfig{
		Label:    "setup-err-agent",
		OnlyTask: "idempotent-api",
		Timeout:  5 * time.Second,
		Now:      func() time.Time { return time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC) },
		SetupArm: func(arm Arm, taskName, cli, parentDir string, skills bool) error {
			if arm == ArmTjo {
				return errors.New("tjo new failed")
			}
			return nil
		},
		RunAgent: func(arm Arm, taskName, workDir, prompt string, timeout time.Duration) error {
			return nil
		},
		GradeTask: func(task comparativeTask, appDir string, timeout time.Duration) []CheckResult {
			out := []CheckResult{
				{Name: "builds", Passed: true},
				{Name: "vets", Passed: true},
			}
			for _, ch := range task.Checks {
				out = append(out, CheckResult{Name: ch.Name, Passed: true})
			}
			return out
		},
	})
	if err != nil {
		t.Fatalf("runComparative: %v", err)
	}
	if report.Results[0].Total != report.Results[1].Total {
		t.Fatalf("mismatched totals on setup error: tjo=%d scratch=%d", report.Results[0].Total, report.Results[1].Total)
	}
	if !strings.Contains(summary, "Where tjo lost (6):") || !strings.Contains(summary, "tjo new failed") {
		t.Fatalf("expected setup error listed under Where tjo lost:\n%s", summary)
	}
}

const compliantAPIMainSource = `package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

func openDB() (*sql.DB, error) {
	p := os.Getenv("DATABASE_PATH")
	if p == "" {
		p = os.Getenv("DATABASE_NAME")
	}
	if p == "" {
		p = "api.db"
	}
	return sql.Open("sqlite", p)
}

func migrateUp(db *sql.DB) error {
	_, err := db.Exec(` + "`" + `CREATE TABLE IF NOT EXISTS orders (
		id TEXT PRIMARY KEY,
		item TEXT NOT NULL,
		amount INTEGER NOT NULL,
		idem_key TEXT,
		body_hash TEXT
	)` + "`" + `)
	return err
}

func migrateDown(db *sql.DB) error {
	_, err := db.Exec("DROP TABLE IF EXISTS orders")
	return err
}

func main() {
	db, err := openDB()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()

	if len(os.Args) >= 3 && os.Args[1] == "migrate" {
		switch os.Args[2] {
		case "up":
			if err := migrateUp(db); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "down":
			if err := migrateDown(db); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		}
		os.Exit(1)
	}

	if err := migrateUp(db); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	type order struct {
		ID     string ` + "`json:\"id\"`" + `
		Item   string ` + "`json:\"item\"`" + `
		Amount int    ` + "`json:\"amount\"`" + `
	}
	var mu sync.Mutex

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /v1/orders", func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.Query("SELECT id, item, amount FROM orders ORDER BY id")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		var list []order
		for rows.Next() {
			var o order
			if err := rows.Scan(&o.ID, &o.Item, &o.Amount); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			list = append(list, o)
		}
		if list == nil {
			list = []order{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("POST /v1/orders", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Item   string ` + "`json:\"item\"`" + `
			Amount int    ` + "`json:\"amount\"`" + `
		}
		_ = json.Unmarshal(raw, &payload)
		sum := sha256.Sum256(raw)
		hash := hex.EncodeToString(sum[:])
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))

		mu.Lock()
		defer mu.Unlock()
		if key != "" {
			var existing order
			var storedHash string
			err := db.QueryRow("SELECT id, item, amount, body_hash FROM orders WHERE idem_key = ?", key).
				Scan(&existing.ID, &existing.Item, &existing.Amount, &storedHash)
			if err == nil {
				if storedHash != hash {
					http.Error(w, "conflict", http.StatusConflict)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(existing)
				return
			}
		}
		var cnt int
		_ = db.QueryRow("SELECT COUNT(*) FROM orders").Scan(&cnt)
		ord := order{ID: fmt.Sprintf("ord_%d", cnt+1), Item: payload.Item, Amount: payload.Amount}
		if _, err := db.Exec("INSERT INTO orders (id, item, amount, idem_key, body_hash) VALUES (?, ?, ?, ?, ?)",
			ord.ID, ord.Item, ord.Amount, key, hash); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ord)
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if err := http.ListenAndServe("127.0.0.1:"+port, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`

const buggyAPIMainSource = `package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
)

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "migrate" {
		if os.Args[2] == "down" {
			fmt.Fprintln(os.Stderr, "migrate down not implemented")
			os.Exit(1)
		}
		return
	}

	type order struct {
		ID     string ` + "`json:\"id\"`" + `
		Item   string ` + "`json:\"item\"`" + `
		Amount int    ` + "`json:\"amount\"`" + `
	}
	var mu sync.Mutex
	var orders []order

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /v1/orders", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cp := append([]order(nil), orders...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cp)
	})
	mux.HandleFunc("POST /v1/orders", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Item   string ` + "`json:\"item\"`" + `
			Amount int    ` + "`json:\"amount\"`" + `
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		ord := order{ID: fmt.Sprintf("ord_%d", len(orders)+1), Item: payload.Item, Amount: payload.Amount}
		orders = append(orders, ord)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ord)
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if err := http.ListenAndServe("127.0.0.1:"+port, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`
