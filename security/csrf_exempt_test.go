package security

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// exemptRouter is a chi router behind DoubleSubmitCSRFMiddleware with one
// exempt glob, /api/*, and one exempt path, /webhooks/stripe. reached says
// which handler a request got to: "exempt" for those two, "protected" for
// every other route, which must have seen a token.
func exemptRouter(reached *string) http.Handler {
	cfg := DefaultCSRFConfig()
	cfg.ExemptGlobs = []string{"/api/*"}
	cfg.ExemptPaths = []string{"/webhooks/stripe"}
	r := chi.NewRouter()
	r.Use(DoubleSubmitCSRFMiddleware(cfg))
	exempt := func(w http.ResponseWriter, _ *http.Request) { *reached = "exempt" }
	protected := func(w http.ResponseWriter, _ *http.Request) { *reached = "protected" }
	r.Post("/api/*", exempt)
	r.Post("/webhooks/stripe", exempt)
	r.Post("/{page}", protected)
	r.Post("/{page}/*", protected)
	return r
}

// tokenless posts to target, as written on the request line, with no token.
func tokenless(t *testing.T, h http.Handler, target string) int {
	t.Helper()
	u, err := url.ParseRequestURI(target)
	if err != nil {
		t.Fatalf("%q: %v", target, err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.URL, req.RequestURI = u, target
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// A path is exempt as the router reads it: a request the router sends to a
// protected route needs a token, however its path is written.
func TestDoubleSubmitCSRFExemptionFollowsTheRoute(t *testing.T) {
	var reached string
	h := exemptRouter(&reached)
	for _, target := range []string{"/api/x", "/api/a%2Fb", "/webhooks/stripe"} {
		reached = ""
		if code := tokenless(t, h, target); code != http.StatusOK || reached != "exempt" {
			t.Errorf("POST %s with no token: %d, reached %q; want the exempt route", target, code, reached)
		}
	}
	for _, target := range []string{"/%61pi/x", "/%61pi", "/webhooks/%73tripe", "/%77ebhooks/stripe", "/other/x"} {
		reached = ""
		if code := tokenless(t, h, target); code != http.StatusForbidden || reached != "" {
			t.Errorf("POST %s with no token: %d, reached %q; want 403", target, code, reached)
		}
	}
}

// The input validator's ExemptPaths follow the route as well: a request the
// router sends to a validated route is validated, however its path is
// written.
func TestInputValidationExemptionFollowsTheRoute(t *testing.T) {
	r := chi.NewRouter()
	r.Use(InputValidationMiddleware(DefaultInputValidationConfig()))
	r.Post("/health", func(w http.ResponseWriter, _ *http.Request) {})
	r.Post("/{page}", func(w http.ResponseWriter, _ *http.Request) {})

	post := func(target string) int {
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Fatalf("%q: %v", target, err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("q=<script>alert(1)</script>"))
		req.URL, req.RequestURI = u, target
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post("/other"); code != http.StatusBadRequest {
		t.Fatalf("a validated route took the payload: %d", code)
	}
	if code := post("/health"); code != http.StatusOK {
		t.Errorf("the exempt route was validated: %d", code)
	}
	if code := post("/%68ealth"); code != http.StatusBadRequest {
		t.Errorf("POST /%%68ealth, which chi routes to /{page}: %d, want 400", code)
	}
}

// A router that cleans paths routes /health/../submit to /submit, so the
// /health exemption must not cover a path with a dot segment, whichever
// side of the validation CleanPath runs on.
func TestInputValidationExemptionRefusesDotSegments(t *testing.T) {
	for _, cleanFirst := range []bool{true, false} {
		r := chi.NewRouter()
		if cleanFirst {
			r.Use(middleware.CleanPath)
		}
		r.Use(InputValidationMiddleware(DefaultInputValidationConfig()))
		if !cleanFirst {
			r.Use(middleware.CleanPath)
		}
		r.Post("/health", func(w http.ResponseWriter, _ *http.Request) {})
		r.Post("/health/*", func(w http.ResponseWriter, _ *http.Request) {})
		r.Post("/{page}", func(w http.ResponseWriter, _ *http.Request) {})

		post := func(target string) int {
			u, err := url.ParseRequestURI(target)
			if err != nil {
				t.Fatalf("%q: %v", target, err)
			}
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("q=<script>alert(1)</script>"))
			req.URL, req.RequestURI = u, target
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			return rec.Code
		}
		for _, target := range []string{"/health", "/health/live", "/health/v1..v2"} {
			if code := post(target); code != http.StatusOK {
				t.Errorf("CleanPath first=%v: the exempt route %s was validated: %d", cleanFirst, target, code)
			}
		}
		for _, target := range []string{"/health/../submit", "/health/%2e%2e/submit", "/health/./../submit"} {
			if code := post(target); code != http.StatusBadRequest {
				t.Errorf("CleanPath first=%v: POST %s, which reaches /submit: %d, want 400", cleanFirst, target, code)
			}
		}
	}
}
