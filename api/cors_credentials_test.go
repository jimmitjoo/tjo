package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func corsGet(origins []string, origin string) *httptest.ResponseRecorder {
	a := New(&APIConfig{Version: "v1", EnableCORS: true, AllowedOrigins: origins})
	a.Router.Get("/v1/me", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.RemoteAddr = "198.51.100.7:1234"
	req.Header.Set("Origin", origin)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

// With "*" api.CORS answered with the request's own origin and
// Allow-Credentials: true, so any site could read credentialed answers;
// browsers refuse "*" with credentials for exactly that reason (#348).
func TestAWildcardOriginGrantsNoCredentials(t *testing.T) {
	rec := corsGet([]string{"*"}, "https://evil.example")
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Allow-Origin = %q, want *", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("Allow-Credentials = %q with a wildcard, want none", got)
	}
}

func TestAWildcardInAListGrantsNoCredentials(t *testing.T) {
	rec := corsGet([]string{"https://app.example", "*"}, "https://evil.example")
	if rec.Header().Get("Access-Control-Allow-Credentials") != "" || rec.Header().Get("Access-Control-Allow-Origin") == "https://evil.example" {
		t.Errorf("a list with * reflected %q with credentials %q",
			rec.Header().Get("Access-Control-Allow-Origin"), rec.Header().Get("Access-Control-Allow-Credentials"))
	}
}

// An answer that depends on the request's Origin must say so, or a shared
// cache hands one origin's Allow-Origin to another.
func TestAnOriginDependentAnswerVariesOnOrigin(t *testing.T) {
	for _, origin := range []string{"https://app.example", "https://other.example"} {
		rec := corsGet([]string{"https://app.example"}, origin)
		if !hasVaryOrigin(rec.Header()) {
			t.Errorf("Origin %s: Vary = %q, want Origin in it", origin, rec.Header().Values("Vary"))
		}
	}
	rec := corsGet([]string{"https://app.example"}, "https://app.example")
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://app.example" || rec.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Errorf("a listed origin lost its credentialed answer: %v", rec.Header())
	}
}

func hasVaryOrigin(h http.Header) bool {
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			if http.CanonicalHeaderKey(strings.TrimSpace(f)) == "Origin" {
				return true
			}
		}
	}
	return false
}
