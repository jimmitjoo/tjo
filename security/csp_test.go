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
			"frame-src 'self' https://js.stripe.com https://hooks.stripe.com",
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

	t.Run("seeds absent fetch directives from their CSP3 fallback so extending never narrows", func(t *testing.T) {
		got := MergeCSP("default-src 'self'", map[string][]string{
			"script-src":  {"https://js.stripe.com"},
			"connect-src": {"https://api.stripe.com"},
			"form-action": {"https://pay.example"},
		})
		for _, want := range []string{
			"default-src 'self'",
			"connect-src 'self' https://api.stripe.com",
			"script-src 'self' https://js.stripe.com",
			"form-action https://pay.example",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("MergeCSP = %q, missing %q", got, want)
			}
		}
		if strings.Contains(got, "form-action 'self'") {
			t.Errorf("non-fetch directive form-action must not inherit default-src: %q", got)
		}

		// frame-src falls back to child-src before default-src.
		frameGot := MergeCSP("default-src 'self'; child-src 'self' https://embed.example", map[string][]string{
			"frame-src": {"https://js.stripe.com"},
		})
		if !strings.Contains(frameGot, "frame-src 'self' https://embed.example https://js.stripe.com") {
			t.Errorf("frame-src fallback to child-src failed: %q", frameGot)
		}

		// script-src-elem falls back to script-src before default-src.
		elemGot := MergeCSP("default-src 'self'; script-src 'self' https://cdn.example", map[string][]string{
			"script-src-elem": {"https://js.stripe.com"},
		})
		if !strings.Contains(elemGot, "script-src-elem 'self' https://cdn.example https://js.stripe.com") {
			t.Errorf("script-src-elem fallback to script-src failed: %q", elemGot)
		}

		// worker-src falls back to child-src, then script-src, then default-src (CSP3 §6.8.3).
		workerGot := MergeCSP("default-src 'self'; script-src 'self' https://cdn.example", map[string][]string{
			"worker-src": {"blob:"},
		})
		if !strings.Contains(workerGot, "worker-src 'self' https://cdn.example blob:") {
			t.Errorf("worker-src fallback to script-src failed: %q", workerGot)
		}

		// Extending default-src and an absent fetch directive in one call seeds
		// the child directive from the updated default-src.
		sameCallGot := MergeCSP("default-src 'self'", map[string][]string{
			"child-src":   {"https://a.example"},
			"default-src": {"https://b.example"},
		})
		if !strings.Contains(sameCallGot, "child-src 'self' https://b.example https://a.example") {
			t.Errorf("same-call fallback seeding failed: %q", sameCallGot)
		}
	})

	t.Run("ignores unsafe sources in script, object, and default directives", func(t *testing.T) {
		base := "default-src 'self'; script-src 'self'"
		unsafe := []string{
			"'unsafe-inline'", "'unsafe-eval'", "'unsafe-hashes'", "*",
			"https:", "http:", "data:", "blob:",
			"https://*", "http://*", "//*", "*:443", "https://*:443", "https://*/app.js",
		}
		for _, dir := range []string{"script-src", "script-src-elem", "script-src-attr", "object-src", "default-src"} {
			got := MergeCSP(base, map[string][]string{dir: unsafe})
			if got != base {
				t.Errorf("MergeCSP(%q, {%q: unsafe}) = %q, want unchanged base", base, dir, got)
			}
		}

		// Subdomain wildcards (not a bare '*') remain allowed in script-src.
		subGot := MergeCSP(base, map[string][]string{
			"script-src": {"https://*.js.stripe.com"},
		})
		if !strings.Contains(subGot, "script-src 'self' https://*.js.stripe.com") {
			t.Errorf("MergeCSP blocked valid subdomain wildcard: %q", subGot)
		}

		// Legitimate non-script extensions still work.
		okGot := MergeCSP("default-src 'self'; style-src 'self'; font-src 'self'", map[string][]string{
			"style-src": {"'unsafe-inline'"},
			"font-src":  {"data:"},
		})
		if !strings.Contains(okGot, "style-src 'self' 'unsafe-inline'") || !strings.Contains(okGot, "font-src 'self' data:") {
			t.Errorf("MergeCSP blocked legitimate style/font extensions: %q", okGot)
		}
	})
}

func TestExtendCSPPanicsOnUnsafeScriptSources(t *testing.T) {
	cases := []struct {
		name       string
		directives map[string][]string
	}{
		{"unsafe-inline in script-src", map[string][]string{"script-src": {"'unsafe-inline'"}}},
		{"wildcard in script-src", map[string][]string{"script-src": {"*"}}},
		{"unsafe-eval in script-src-elem", map[string][]string{"script-src-elem": {"'unsafe-eval'"}}},
		{"unsafe-hashes in script-src-attr", map[string][]string{"script-src-attr": {"'unsafe-hashes'"}}},
		{"scheme-only data: in object-src", map[string][]string{"object-src": {"data:"}}},
		{"scheme-only https: in default-src", map[string][]string{"default-src": {"https:"}}},
		{"bare wildcard host https://* in script-src", map[string][]string{"script-src": {"https://*"}}},
		{"bare wildcard host *:443 in script-src", map[string][]string{"script-src": {"*:443"}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("ExtendCSP(%v) did not panic, want panic", tc.directives)
				}
			}()
			_ = ExtendCSP(tc.directives)
		})
	}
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
		"frame-src 'self' https://js.stripe.com https://hooks.stripe.com",
	} {
		if !strings.Contains(checkoutCSP, want) {
			t.Errorf("GET /checkout CSP = %q, missing %q", checkoutCSP, want)
		}
	}
	if strings.Contains(checkoutCSP, "mutated.example") {
		t.Errorf("caller map mutation leaked into ExtendCSP: %q", checkoutCSP)
	}
}
