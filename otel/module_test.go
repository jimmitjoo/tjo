package otel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

var otelEnv = []string{
	"OTEL_ENABLED", "OTEL_SERVICE_NAME", "OTEL_SERVICE_VERSION", "OTEL_ENVIRONMENT", "OTEL_EXPORTER",
	"OTEL_ENDPOINT", "OTEL_INSECURE", "OTEL_SAMPLER", "OTEL_SAMPLE_RATIO", "OTEL_ENABLE_METRICS", "OTEL_METRICS_ENABLED",
}

func clearOTelEnv(t *testing.T) {
	t.Helper()
	for _, key := range otelEnv {
		t.Setenv(key, "")
	}
}

// TestModule_MatchesTheProviderTheCoreBuilt pins the module to the provider
// the framework configured for itself, because the framework's is gone (#97)
// and the module is now the only one.
//
// They differed. NewModule read the environment when it was constructed, which
// for an argument to tjo.New is before .env is loaded. It read
// OTEL_METRICS_ENABLED where the framework and its configuration reference
// read OTEL_ENABLE_METRICS. And it accepted only the string "true" where the
// framework accepted anything strconv.ParseBool does.
func TestModule_MatchesTheProviderTheCoreBuilt(t *testing.T) {
	clearOTelEnv(t)

	m := NewModule()

	// What godotenv does inside New, after the module already exists.
	t.Setenv("OTEL_ENABLED", "1")
	t.Setenv("OTEL_SERVICE_NAME", "orders")
	t.Setenv("OTEL_SERVICE_VERSION", "1.2.3")
	t.Setenv("OTEL_ENVIRONMENT", "production")
	t.Setenv("OTEL_EXPORTER", "none")
	t.Setenv("OTEL_INSECURE", "true")
	t.Setenv("OTEL_ENABLE_METRICS", "true")

	if err := m.Initialize(nil); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(context.Background())

	if m.Provider == nil {
		t.Fatal("no provider: the settings loaded after NewModule were ignored")
	}

	got := m.Provider.Config()
	want := Config{
		ServiceName:    "orders",
		ServiceVersion: "1.2.3",
		Environment:    "production",
		Exporter:       ExporterNone,
		Insecure:       true,
		Sampler:        SamplerAlways,
		SampleRatio:    1.0,
		EnableTracing:  true,
		EnableMetrics:  true,
	}
	if got.ServiceName != want.ServiceName || got.ServiceVersion != want.ServiceVersion ||
		got.Environment != want.Environment || got.Exporter != want.Exporter || got.Insecure != want.Insecure ||
		got.Sampler != want.Sampler || got.SampleRatio != want.SampleRatio ||
		got.EnableTracing != want.EnableTracing || got.EnableMetrics != want.EnableMetrics {
		t.Errorf("config =\n%+v\nwant\n%+v", got, want)
	}
}

// TestModule_HTTPMiddlewareTracesARequest is the hook the framework calls
// while it builds the router. Tracing has to wrap every other middleware, and
// the router is built before any module is initialised, so the module cannot
// wait for Initialize to produce it.
func TestModule_HTTPMiddlewareTracesARequest(t *testing.T) {
	clearOTelEnv(t)

	m := NewModule()

	t.Setenv("OTEL_ENABLED", "true")
	t.Setenv("OTEL_SERVICE_NAME", "orders")
	t.Setenv("OTEL_EXPORTER", "none")

	middleware, err := m.HTTPMiddleware()
	if err != nil {
		t.Fatal(err)
	}
	if middleware == nil {
		t.Fatal("tracing is enabled and the module returned no middleware")
	}
	defer m.Shutdown(context.Background())

	recorder := tracetest.NewSpanRecorder()
	m.Provider.TracerProvider().RegisterSpanProcessor(recorder)

	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orders", nil))

	if n := len(recorder.Ended()); n != 1 {
		t.Errorf("%d spans recorded for one request, want 1", n)
	}

	// Initialize still runs afterwards, and must not build a second provider:
	// the first one is the one the router's middleware reports to.
	provider := m.Provider
	if err := m.Initialize(nil); err != nil {
		t.Fatal(err)
	}
	if m.Provider != provider {
		t.Error("Initialize replaced the provider the middleware was built on")
	}
}

// Disabled tracing has to be a nil middleware and no error, so the same binary
// runs where no collector is configured.
func TestModule_HTTPMiddlewareIsNilWhenTracingIsOff(t *testing.T) {
	clearOTelEnv(t)

	middleware, err := NewModule().HTTPMiddleware()
	if err != nil {
		t.Fatal(err)
	}
	if middleware != nil {
		t.Error("tracing is not configured and the module returned a middleware")
	}
}
