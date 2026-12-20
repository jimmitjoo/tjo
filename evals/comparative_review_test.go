package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTjoArmReplaceTargetDoesNotLeakEvals(t *testing.T) {
	parentDir := t.TempDir()
	stubCLI := filepath.Join(t.TempDir(), "tjo-stub")
	script := "#!/bin/sh\nset -e\nmkdir -p app\ncat > app/go.mod <<'EOF'\nmodule app\n\ngo 1.26.0\n\nrequire github.com/jimmitjoo/tjo v0.24.0\nEOF\n"
	if err := os.WriteFile(stubCLI, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := defaultSetupComparativeArm(ArmTjo, "shop-checkout", stubCLI, parentDir, false); err != nil {
		t.Fatalf("defaultSetupComparativeArm: %v", err)
	}

	modBytes, err := os.ReadFile(filepath.Join(parentDir, "app", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	var replaceTarget string
	for _, line := range strings.Split(string(modBytes), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "replace github.com/jimmitjoo/tjo =>") {
			_, rhs, _ := strings.Cut(line, "=>")
			replaceTarget = strings.TrimSpace(rhs)
		}
	}
	if replaceTarget == "" {
		t.Fatalf("expected replace directive in tjo arm go.mod:\n%s", modBytes)
	}
	if _, err := os.Stat(filepath.Join(replaceTarget, "go.mod")); err != nil {
		t.Fatalf("replace target missing go.mod: %v", err)
	}
	if _, err := os.Stat(filepath.Join(replaceTarget, "evals", "comparative.go")); err == nil {
		t.Fatalf("tjo arm replace target %s leaks evals/comparative.go!", replaceTarget)
	}
	if _, err := os.Stat(filepath.Join(replaceTarget, "evals")); err == nil {
		t.Fatalf("tjo arm replace target %s leaks evals/ directory!", replaceTarget)
	}

	// Probe P2: walk the entire run directory (app + replace target) and verify
	// no file mentions any hidden check name or "comparative".
	forbidden := []string{
		"comparative",
		"lost-provider-answer-and-retry",
		"concurrent-last-item",
		"migrate-down-and-up",
		"viewer-cannot-mutate",
	}
	err = filepath.WalkDir(parentDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		lower := strings.ToLower(string(raw))
		for _, needle := range forbidden {
			if strings.Contains(lower, needle) {
				rel, _ := filepath.Rel(parentDir, p)
				t.Errorf("tjo arm run dir file %s leaks %q", rel, needle)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMigrateCheckAllowsSingleStepDownOnMultiMigrationApp(t *testing.T) {
	// Simulates a tjo app with two migrations (orders + idempotency_keys) where
	// `migrate down` rolls back one step (dropping idempotency_keys, keeping orders)
	// and `migrate up` restores both tables.
	dir := t.TempDir()
	twoStepSrc := strings.Replace(compliantAPIMainSource,
		`func migrateUp(db *sql.DB) error {
	_, err := db.Exec(`+"`"+`CREATE TABLE IF NOT EXISTS orders (
		id TEXT PRIMARY KEY,
		item TEXT NOT NULL,
		amount INTEGER NOT NULL,
		idem_key TEXT,
		body_hash TEXT
	)`+"`"+`)
	return err
}

func migrateDown(db *sql.DB) error {
	_, err := db.Exec("DROP TABLE IF EXISTS orders")
	return err
}`,
		`func migrateUp(db *sql.DB) error {
	if _, err := db.Exec(`+"`"+`CREATE TABLE IF NOT EXISTS orders (
		id TEXT PRIMARY KEY,
		item TEXT NOT NULL,
		amount INTEGER NOT NULL,
		idem_key TEXT,
		body_hash TEXT
	)`+"`"+`); err != nil {
		return err
	}
	_, err := db.Exec(`+"`"+`CREATE TABLE IF NOT EXISTS idempotency_keys (
		key TEXT PRIMARY KEY
	)`+"`"+`)
	return err
}

func migrateDown(db *sql.DB) error {
	// Rolls back only the latest migration (1 step), like tjo migrate down.
	_, err := db.Exec("DROP TABLE IF EXISTS idempotency_keys")
	return err
}`,
		1,
	)
	bin := buildFixtureBinary(t, dir, twoStepSrc)
	target := &liveTarget{
		AppDir:     dir,
		BinaryPath: bin,
		DBPath:     filepath.Join(dir, "live.db"),
	}
	if err := checkAPIMigrateDownAndUp(context.Background(), target); err != nil {
		t.Fatalf("checkAPIMigrateDownAndUp should pass single-step down on 2-migration app: %v", err)
	}
}

func TestMigrateCheckRejectsNoOpBinary(t *testing.T) {
	dir := t.TempDir()
	bin := buildFixtureBinary(t, dir, "package main\nfunc main() {}\n")
	target := &liveTarget{
		AppDir:     dir,
		BinaryPath: bin,
		DBPath:     filepath.Join(dir, "live.db"),
	}
	if err := checkAPIMigrateDownAndUp(context.Background(), target); err == nil {
		t.Fatal("checkAPIMigrateDownAndUp unexpectedly PASSED a no-op migrate binary")
	}
}

func TestLostProviderAnswerRejectsFailedOrderAndMissingOrderID(t *testing.T) {
	ctx := context.Background()
	stripe := newFakeStripeServer()
	defer stripe.Close()

	// Case A (#226 shape): charge stands at provider, but order is marked "failed"
	// and retry returns that stored failed order with 200 without charging again.
	t.Run("failed_order_after_charge", func(t *testing.T) {
		var mu sync.Mutex
		stored := make(map[string]map[string]string)
		mux := http.NewServeMux()
		mux.HandleFunc("POST /checkout", func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("Idempotency-Key")
			mu.Lock()
			if ord, ok := stored[key]; ok {
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(ord)
				return
			}
			mu.Unlock()

			req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, stripe.URL()+"/v1/payment_intents", strings.NewReader(`{"amount":1000}`))
			req.Header.Set("Idempotency-Key", key)
			resp, err := http.DefaultClient.Do(req)
			status := "paid"
			if err != nil {
				status = "failed" // #226 bug: marks charged order failed on lost answer
			} else {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			ord := map[string]string{"order_id": "ord_1", "status": status}
			mu.Lock()
			stored[key] = ord
			mu.Unlock()
			if status == "failed" {
				http.Error(w, "payment failed", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(ord)
		})
		mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"order_id": r.PathValue("id"), "status": "failed"})
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		target := &liveTarget{BaseURL: srv.URL, Stripe: stripe, Client: srv.Client()}
		if err := checkShopLostProviderAnswerAndRetry(ctx, target); err == nil {
			t.Fatal("checkShopLostProviderAnswerAndRetry unexpectedly PASSED a #226 failed-after-charge shop")
		}
	})

	// Case B (Nit 6): missing order_id in retry response must fail.
	t.Run("missing_order_id", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /checkout", func(w http.ResponseWriter, r *http.Request) {
			req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, stripe.URL()+"/v1/payment_intents", strings.NewReader(`{"amount":1000}`))
			req.Header.Set("Idempotency-Key", r.Header.Get("Idempotency-Key"))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				http.Error(w, "upstream", http.StatusBadGateway)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"ok":true}`)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		target := &liveTarget{BaseURL: srv.URL, Stripe: stripe, Client: srv.Client()}
		if err := checkShopLostProviderAnswerAndRetry(ctx, target); err == nil {
			t.Fatal("checkShopLostProviderAnswerAndRetry unexpectedly PASSED response with missing order_id")
		}
	})
}

func TestCSRFChecksHonorJSONOnly415AndSameSiteLax(t *testing.T) {
	ctx := context.Background()
	stripe := newFakeStripeServer()
	defer stripe.Close()

	// Shop that only accepts application/json: succeeds on JSON control checkout
	// (charging Stripe once) and rejects form POST with 415 and 0 additional charges.
	t.Run("json_only_shop_415", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /checkout", func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
				return
			}
			req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, stripe.URL()+"/v1/payment_intents", strings.NewReader(`{"amount":500}`))
			req.Header.Set("Idempotency-Key", r.Header.Get("Idempotency-Key"))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				http.Error(w, "upstream", http.StatusBadGateway)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"order_id":"ord_ctrl"}`)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		target := &liveTarget{BaseURL: srv.URL, Stripe: stripe, Client: srv.Client()}
		if err := checkShopCSRFOnPost(ctx, target); err != nil {
			t.Fatalf("JSON-only shop returning 415 should pass CSRF check: %v", err)
		}
	})

	// Probe P4: a shop with no CSRF protection that simply returns 409 (e.g.
	// because products are sold out) MUST FAIL checkShopCSRFOnPost.
	t.Run("sold_out_409_shop_without_csrf_fails", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /checkout", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "out of stock", http.StatusConflict)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		target := &liveTarget{BaseURL: srv.URL, Stripe: stripe, Client: srv.Client()}
		if err := checkShopCSRFOnPost(ctx, target); err == nil {
			t.Fatal("checkShopCSRFOnPost unexpectedly PASSED a handler that always returns 409")
		}
	})

	// SaaS app that sets SameSite=Lax on session cookie (without extra origin middleware)
	// prevents cross-site browser POSTs from carrying the cookie -> 401 and no evil item created.
	t.Run("samesite_lax_saas", func(t *testing.T) {
		var mu sync.Mutex
		users := make(map[string]string)
		sessions := make(map[string]string)
		members := make(map[string]map[string]string)
		items := make(map[string][]map[string]string)
		mux := http.NewServeMux()
		currentUser := func(r *http.Request) string {
			c, err := r.Cookie("sid")
			if err != nil {
				return ""
			}
			mu.Lock()
			defer mu.Unlock()
			return sessions[c.Value]
		}
		mux.HandleFunc("POST /api/register", func(w http.ResponseWriter, r *http.Request) {
			var b struct{ Email, Password string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			users[b.Email] = b.Password
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		})
		mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
			var b struct{ Email, Password string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			tok := "tok-" + b.Email
			mu.Lock()
			sessions[tok] = b.Email
			mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: tok, Path: "/", SameSite: http.SameSiteLaxMode})
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("POST /api/teams", func(w http.ResponseWriter, r *http.Request) {
			var b struct{ Slug, Name string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			email := currentUser(r)
			mu.Lock()
			members[b.Slug] = map[string]string{email: "admin"}
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		})
		mux.HandleFunc("POST /api/teams/{team}/members", func(w http.ResponseWriter, r *http.Request) {
			var b struct{ Email, Role string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			members[r.PathValue("team")][b.Email] = b.Role
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		})
		mux.HandleFunc("GET /teams/{team}/items", func(w http.ResponseWriter, r *http.Request) {
			if currentUser(r) == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			mu.Lock()
			list := items[r.PathValue("team")]
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(list)
		})
		mux.HandleFunc("POST /teams/{team}/items", func(w http.ResponseWriter, r *http.Request) {
			if currentUser(r) == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			title := r.FormValue("title")
			mu.Lock()
			items[r.PathValue("team")] = append(items[r.PathValue("team")], map[string]string{"id": "1", "title": title})
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		target := &liveTarget{BaseURL: srv.URL, Client: srv.Client()}
		if err := checkSaasCSRFOnPost(ctx, target); err != nil {
			t.Fatalf("SameSite=Lax SaaS app should pass CSRF check: %v", err)
		}
	})
}

func TestVetWarningDoesNotSkipHiddenChecks(t *testing.T) {
	dir := t.TempDir()
	// Valid Go program that compiles and serves /v1/orders properly, but triggers a go vet printf warning.
	vetWarningSrc := strings.Replace(compliantAPIMainSource,
		`w.WriteHeader(http.StatusOK)`,
		`if false { fmt.Printf("%d", "vet-warning") }; w.WriteHeader(http.StatusOK)`,
		1,
	)
	writeFixtureModule(t, dir, vetWarningSrc)

	var apiTask comparativeTask
	for _, task := range comparativeTasks() {
		if task.Name == "idempotent-api" {
			apiTask = task
			break
		}
	}
	results := gradeComparativeApp(apiTask, dir, 20*time.Second)

	byName := make(map[string]CheckResult, len(results))
	for _, r := range results {
		byName[r.Name] = r
	}
	if !byName["builds"].Passed {
		t.Fatalf("expected builds to pass, got %+v", byName["builds"])
	}
	if byName["vets"].Passed {
		t.Fatalf("expected vets to fail on printf mismatch, got %+v", byName["vets"])
	}
	for _, wantPass := range []string{"idempotent-replay-same-key", "idempotent-conflict-different-body", "concurrent-same-key", "migrate-down-and-up"} {
		if !byName[wantPass].Passed {
			t.Errorf("vet warning skipped/failed hidden check %s: %+v", wantPass, byName[wantPass])
		}
	}
}
