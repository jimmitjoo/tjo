package security

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// A request path is the client's to write. Whatever it is, a POST with no
// token reaches no route but an exempt one: the exemption is decided on the
// path the router routes on (#181).
func FuzzDoubleSubmitCSRFExemptions(f *testing.F) {
	for _, seed := range []string{
		"/api/x", "/api/", "/api", "/apix", "/api/../x", "/api/a%2Fb",
		"/webhooks/stripe", "/webhooks/stripe/", "/webhooks//stripe",
		"/%61pi/x", "/webhooks/%73tripe", "/%2Fapi/x", "//api/x", "/a/x",
	} {
		f.Add(seed)
	}
	var reached string
	h := exemptRouter(&reached)
	f.Fuzz(func(t *testing.T, target string) {
		u, err := url.ParseRequestURI(target)
		if err != nil || u.Host != "" || u.Scheme != "" {
			return
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.URL, req.RequestURI = u, target
		reached = ""
		h.ServeHTTP(httptest.NewRecorder(), req)
		if reached == "protected" {
			t.Fatalf("POST %q (path %q, raw %q) with no token reached a protected route", target, u.Path, u.RawPath)
		}
	})
}
