package security

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMergeCSP(t *testing.T) {
	t.Run("extends existing directives and preserves custom directives", func(t *testing.T) {
		base := "default-src 'self'; script-src 'self'; object-src 'none'; report-to csp-endpoint"
		got := MergeCSP(base, map[string][]string{
			"script-src":  {"https://js.stripe.com"},
			"frame-src":   {"https://js.stripe.com", "https://hooks.stripe.com"},
			"form-action": {"'self'"},
		})

		for _, want := range []string{
			"default-src 'self'",
			"script-src 'self' https://js.stripe.com",
			"object-src 'none'",
			"report-to csp-endpoint",
			"form-action 'self'",
			"frame-src https://js.stripe.com https://hooks.stripe.com",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("MergeCSP = %q, missing %q", got, want)
			}
		}
	})

	t.Run("replaces none when adding real sources to a none directive", func(t *testing.T) {
		base := "default-src 'self'; frame-src 'none'"
		got := MergeCSP(base, map[string][]string{
			"frame-src": {"https://js.stripe.com"},
		})
		want := "default-src 'self'; frame-src https://js.stripe.com"
		if got != want {
			t.Errorf("MergeCSP = %q, want %q", got, want)
		}
	})

	t.Run("is idempotent and deduplicates sources", func(t *testing.T) {
		ext := map[string][]string{
			"script-src": {"'self'", "https://js.stripe.com", "https://js.stripe.com"},
			"frame-src":  {"https://js.stripe.com"},
		}
		once := MergeCSP(ProductionSecurityConfig().ContentSecurityPolicy, ext)
		twice := MergeCSP(once, ext)
		if once != twice {
			t.Errorf("MergeCSP is not idempotent:\n once: %q\ntwice: %q", once, twice)
		}
		if strings.Count(once, "https://js.stripe.com") != 2 {
			t.Errorf("expected https://js.stripe.com once in script-src and once in frame-src, got %q", once)
		}
	})

	t.Run("falls back to production CSP when base is empty", func(t *testing.T) {
		got := MergeCSP("", map[string][]string{
			"script-src": {"https://js.stripe.com"},
		})
		for _, want := range []string{
			"default-src 'self'",
			"script-src 'self' https://js.stripe.com",
			"frame-ancestors 'none'",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("MergeCSP empty base = %q, missing %q", got, want)
			}
		}
	})

	t.Run("drops directive and header injection characters", func(t *testing.T) {
		got := MergeCSP("default-src 'self'; script-src 'self'", map[string][]string{
			"script-src":          {"https://js.stripe.com", "https://bad.example; object-src *", "https://crlf.example\r\nX-Injected: 1"},
			"bad;name":            {"'self'"},
			"evil\r\nX-Header: 1": {"'self'"},
		})
		if strings.Contains(got, "object-src") || strings.Contains(got, "X-Injected") || strings.Contains(got, "X-Header") || strings.Contains(got, "bad;name") {
			t.Errorf("MergeCSP allowed injected directive/header: %q", got)
		}
		if !strings.Contains(got, "script-src 'self' https://js.stripe.com") {
			t.Errorf("MergeCSP dropped valid source: %q", got)
		}
	})
}

func TestExtendCSPMiddlewareThroughRouter(t *testing.T) {
	cfg := ProductionSecurityConfig()
	cfg.ContentSecurityPolicy += "; object-src 'none'; report-to csp-endpoint"

	sources := map[string][]string{
		"script-src": {"https://js.stripe.com"},
		"frame-src":  {"https://js.stripe.com", "https://hooks.stripe.com"},
	}
	extMiddleware := ExtendCSP(sources)

	// Mutating the caller's map after constructing ExtendCSP must not affect the middleware.
	sources["script-src"][0] = "https://mutated.example"
	sources["connect-src"] = []string{"https://mutated.example"}

	mux := http.NewServeMux()
	mux.Handle("/plain", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	mux.Handle("/checkout", extMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))

	app := SecurityHeadersMiddleware(cfg)(mux)

	// Plain route keeps the untouched framework policy.
	plainRec := httptest.NewRecorder()
	app.ServeHTTP(plainRec, httptest.NewRequest(http.MethodGet, "/plain", nil))
	plainCSP := plainRec.Header().Get("Content-Security-Policy")
	if plainCSP != cfg.ContentSecurityPolicy {
		t.Errorf("GET /plain CSP = %q, want %q", plainCSP, cfg.ContentSecurityPolicy)
	}

	// Checkout route extends the configured policy without losing custom directives.
	checkoutRec := httptest.NewRecorder()
	app.ServeHTTP(checkoutRec, httptest.NewRequest(http.MethodGet, "/checkout", nil))
	checkoutCSP := checkoutRec.Header().Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'self'",
		"script-src 'self' https://js.stripe.com",
		"object-src 'none'",
		"report-to csp-endpoint",
		"frame-src https://js.stripe.com https://hooks.stripe.com",
	} {
		if !strings.Contains(checkoutCSP, want) {
			t.Errorf("GET /checkout CSP = %q, missing %q", checkoutCSP, want)
		}
	}
	if strings.Contains(checkoutCSP, "mutated.example") {
		t.Errorf("caller map mutation leaked into ExtendCSP: %q", checkoutCSP)
	}
}
