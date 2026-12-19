package otel_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestSpansCarryNoQueryValues is #273, through the router with the real
// module. The request span recorded the raw query string as http.query, while
// sanitizeURL stripped it from http.url on purpose, so every secret passed in
// a URL went to the trace collector: Klarna's notification token at
// /webhooks/klarna?token=..., the password reset link's token, a signed
// download's signature. A bare key (/confirm?<secret>) is a value too, which
// is why keeping the keys would not be enough.
func TestSpansCarryNoQueryValues(t *testing.T) {
	m := otel.NewModule()
	app := newFromDotEnv(t, m, map[string]string{
		"OTEL_ENABLED": "true", "OTEL_SERVICE_NAME": "shop", "OTEL_EXPORTER": "none",
	})
	recorder := tracetest.NewSpanRecorder()
	m.Provider.TracerProvider().RegisterSpanProcessor(recorder)

	app.ExemptCSRF("/webhooks/klarna")
	app.HTTP.Router.Post("/webhooks/klarna", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	app.HTTP.Router.Get("/reset-password", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	const (
		klarnaToken = "0123456789abcdef0123456789abcdef"
		resetToken  = "resettokenresettokenresettoken42"
		bareKey     = "barekeysecretbarekeysecretbare77"
		password    = "userinfopasswordnottobeexported9"
		opaque      = "opaqueurlsecretopaqueurlsecret55"
	)
	requests := []*http.Request{
		httptest.NewRequest(http.MethodPost, "/webhooks/klarna?token="+klarnaToken, strings.NewReader("{}")),
		httptest.NewRequest(http.MethodGet, "/reset-password?email=a%40example.com&token="+resetToken+"#frag", nil),
		httptest.NewRequest(http.MethodGet, "/reset-password?"+bareKey, nil),
		// An absolute-form request target, which a client may send and the
		// server parses with its userinfo: http.url is built from r.URL.
		httptest.NewRequest(http.MethodGet, "http://admin:"+password+"@example.com/reset-password", nil),
		// The same with no "//": net/http parses it as an opaque URL, and
		// the secret lands in r.URL.Opaque.
		httptest.NewRequest(http.MethodGet, "http:"+opaque+"@example.com/reset-password", nil),
		// An empty query sets ForceQuery, which would print a bare "?".
		httptest.NewRequest(http.MethodGet, "/reset-password?", nil),
	}
	secrets := []string{klarnaToken, resetToken, bareKey, password, opaque, "a@example.com", "a%40example.com"}

	for _, req := range requests {
		app.HTTP.Router.ServeHTTP(httptest.NewRecorder(), req)
	}

	spans := recorder.Ended()
	if len(spans) != len(requests) {
		t.Fatalf("%d spans for %d requests: this test proves nothing without them", len(spans), len(requests))
	}
	for _, s := range spans {
		for _, secret := range secrets {
			if strings.Contains(s.Name(), secret) {
				t.Errorf("span name %q carries %q", s.Name(), secret)
			}
			for _, a := range s.Attributes() {
				if strings.Contains(a.Value.String(), secret) {
					t.Errorf("span %q attribute %s = %q carries %q", s.Name(), a.Key, a.Value.String(), secret)
				}
			}
			for _, e := range s.Events() {
				for _, a := range e.Attributes {
					if strings.Contains(a.Value.String(), secret) {
						t.Errorf("span %q event %q attribute %s carries %q", s.Name(), e.Name, a.Key, secret)
					}
				}
			}
		}
		for _, a := range s.Attributes() {
			if a.Key == "http.query" {
				t.Errorf("span %q still has http.query = %q", s.Name(), a.Value.String())
			}
			if v := a.Value.String(); (a.Key == "http.url" || a.Key == "http.target") && strings.Contains(v, "?") {
				t.Errorf("span %q attribute %s = %q has a query", s.Name(), a.Key, v)
			}
		}
	}
}
