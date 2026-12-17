package otel_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestTracingWrapsTheRequestsTheRouterRejects is the middleware order, tested
// through the router with the real module. The core used to mount tracing
// first, from a provider it built itself. As a module it initialises after
// the router exists, and mounting its middleware from Initialize would put it
// innermost, behind session and CSRF, where every request they turn away is
// missing from the traces. A rejected request is the one most worth a span.
func TestTracingWrapsTheRequestsTheRouterRejects(t *testing.T) {
	m := otel.NewModule()
	app := newFromDotEnv(t, m, map[string]string{
		"OTEL_ENABLED": "true", "OTEL_SERVICE_NAME": "orders", "OTEL_EXPORTER": "none",
	})
	if m.Provider == nil {
		t.Fatal("the module has no provider after New")
	}
	recorder := tracetest.NewSpanRecorder()
	m.Provider.TracerProvider().RegisterSpanProcessor(recorder)

	app.HTTP.Router.Post("/orders", func(w http.ResponseWriter, r *http.Request) {
		t.Error("the handler ran: the request was supposed to be rejected before it")
	})

	// No CSRF token, so the router answers before the handler does.
	rec := httptest.NewRecorder()
	app.HTTP.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/orders", nil))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want the router's 403: this test proves nothing unless the request is rejected", rec.Code)
	}
	if n := len(recorder.Ended()); n != 1 {
		t.Errorf("%d spans for a rejected request, want 1: tracing is not the outermost middleware", n)
	}
}
