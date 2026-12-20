package otel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func attrMap(attrs []attribute.KeyValue) map[string]attribute.Value {
	m := make(map[string]attribute.Value, len(attrs))
	for _, a := range attrs {
		m[string(a.Key)] = a.Value
	}
	return m
}

// Regression (#475): HTTP server spans emit stable OTel semconv attributes by
// default, and emit both stable and legacy v1.24 names when
// OTEL_SEMCONV_STABILITY_OPT_IN=http/dup is set.
func TestMiddleware_SemconvAttributesAndDupOptIn(t *testing.T) {
	runRequest := func(t *testing.T, optIn string) map[string]attribute.Value {
		t.Helper()
		t.Setenv("OTEL_SEMCONV_STABILITY_OPT_IN", optIn)

		recorder := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		defer tp.Shutdown(context.Background())

		p := &Provider{
			config:         Config{ServiceName: "test-svc", EnableTracing: true},
			tracerProvider: tp,
			tracer:         tp.Tracer("test-svc"),
		}

		r := chi.NewRouter()
		r.Use(p.Middleware())
		r.Post("/orders/{id}", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		req := httptest.NewRequest(http.MethodPost, "http://api.example.test:8080/orders/42?secret=abc", strings.NewReader(`{"a":1}`))
		req.Header.Set("User-Agent", "tjo-client/1.0")
		req.RemoteAddr = "203.0.113.9:54321"
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201", rec.Code)
		}

		spans := recorder.Ended()
		if len(spans) != 1 {
			t.Fatalf("ended spans = %d, want 1", len(spans))
		}
		if spans[0].Name() != "POST /orders/{id}" {
			t.Errorf("span name = %q, want %q", spans[0].Name(), "POST /orders/{id}")
		}
		return attrMap(spans[0].Attributes())
	}

	t.Run("default emits stable semconv attributes only", func(t *testing.T) {
		attrs := runRequest(t, "")
		wantStrings := map[string]string{
			"http.request.method":  "POST",
			"http.route":           "/orders/{id}",
			"url.scheme":           "http",
			"server.address":       "api.example.test",
			"user_agent.original":  "tjo-client/1.0",
			"network.peer.address": "203.0.113.9",
		}
		for k, want := range wantStrings {
			v, ok := attrs[k]
			if !ok || v.AsString() != want {
				t.Errorf("attr %s = %q (ok=%v), want %q", k, v.String(), ok, want)
			}
		}
		if v, ok := attrs["http.response.status_code"]; !ok || v.AsInt64() != http.StatusCreated {
			t.Errorf("http.response.status_code = %v (ok=%v), want 201", v.String(), ok)
		}
		if v, ok := attrs["server.port"]; !ok || v.AsInt64() != 8080 {
			t.Errorf("server.port = %v (ok=%v), want 8080", v.String(), ok)
		}
		if v, ok := attrs["http.request.header.content-length"]; !ok || len(v.AsStringSlice()) != 1 || v.AsStringSlice()[0] != "7" {
			t.Errorf("http.request.header.content-length = %v (ok=%v), want [\"7\"]", v.String(), ok)
		}

		for _, legacy := range []string{
			"http.method",
			"http.status_code",
			"http.scheme",
			"net.host.name",
			"http.user_agent",
			"http.request_content_length",
			"net.sock.peer.addr",
			"http.url",
			"http.target",
			"url.full",
			"url.path",
			"url.query",
		} {
			if _, exists := attrs[legacy]; exists {
				t.Errorf("default mode must not emit %s", legacy)
			}
		}
	})

	t.Run("OTEL_SEMCONV_STABILITY_OPT_IN=http/dup emits both stable and legacy attributes", func(t *testing.T) {
		attrs := runRequest(t, "http/dup")
		for _, key := range []string{
			"http.request.method",
			"http.response.status_code",
			"url.scheme",
			"server.address",
			"user_agent.original",
			"http.request.header.content-length",
			"network.peer.address",
			"http.method",
			"http.status_code",
			"http.scheme",
			"net.host.name",
			"http.user_agent",
			"http.request_content_length",
			"net.sock.peer.addr",
		} {
			if _, ok := attrs[key]; !ok {
				t.Errorf("http/dup missing attribute %s", key)
			}
		}
	})
}

func TestConfig_RejectsRemovedZipkinExporter(t *testing.T) {
	cfg := Config{
		ServiceName: "test-svc",
		Endpoint:    "http://localhost:9411/api/v2/spans",
		Exporter:    ExporterType("zipkin"),
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() accepted removed zipkin exporter; expected error")
	}
}

func TestProvider_ResourceUsesDeploymentEnvironmentName(t *testing.T) {
	p, err := New(Config{
		ServiceName:    "test-svc",
		ServiceVersion: "1.2.3",
		Environment:    "production",
		Exporter:       ExporterNone,
		EnableTracing:  true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Shutdown(context.Background())

	res, err := p.createResource(context.Background())
	if err != nil {
		t.Fatalf("createResource: %v", err)
	}
	attrs := attrMap(res.Attributes())
	if v, ok := attrs["deployment.environment.name"]; !ok || v.AsString() != "production" {
		t.Errorf("deployment.environment.name = %v (ok=%v), want production", v.String(), ok)
	}
}

// Fail-first regression (#559 review): standard HTTP methods stay as-is with
// no http.request.method_original, while non-standard or attacker-crafted
// methods normalize to _OTHER (and span prefix HTTP) with the raw value in
// http.request.method_original to prevent unbounded cardinality.
func TestMiddleware_NormalizesHTTPMethod(t *testing.T) {
	cases := []struct {
		raw        string
		wantMethod string
		wantSpan   string
		wantOrig   string
	}{
		{http.MethodGet, "GET", "GET /items", ""},
		{http.MethodHead, "HEAD", "HEAD /items", ""},
		{http.MethodPost, "POST", "POST /items", ""},
		{http.MethodPut, "PUT", "PUT /items", ""},
		{http.MethodDelete, "DELETE", "DELETE /items", ""},
		{http.MethodConnect, "CONNECT", "CONNECT", ""},
		{http.MethodOptions, "OPTIONS", "OPTIONS /items", ""},
		{http.MethodTrace, "TRACE", "TRACE /items", ""},
		{http.MethodPatch, "PATCH", "PATCH /items", ""},
		{"PROPFIND", "_OTHER", "HTTP", "PROPFIND"},
		{"CUSTOM_SCAN_42", "_OTHER", "HTTP", "CUSTOM_SCAN_42"},
		{"get", "_OTHER", "HTTP", "get"},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer tp.Shutdown(context.Background())

			p := &Provider{
				config:         Config{ServiceName: "test-svc", EnableTracing: true},
				tracerProvider: tp,
				tracer:         tp.Tracer("test-svc"),
			}

			r := chi.NewRouter()
			r.Use(p.Middleware())
			r.HandleFunc("/items", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(tc.raw, "http://api.example.test/items", nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			spans := recorder.Ended()
			if len(spans) != 1 {
				t.Fatalf("ended spans = %d, want 1", len(spans))
			}
			if spans[0].Name() != tc.wantSpan {
				t.Errorf("span name = %q, want %q", spans[0].Name(), tc.wantSpan)
			}
			attrs := attrMap(spans[0].Attributes())
			if v, ok := attrs["http.request.method"]; !ok || v.AsString() != tc.wantMethod {
				t.Errorf("http.request.method = %q (ok=%v), want %q", v.String(), ok, tc.wantMethod)
			}
			orig, hasOrig := attrs["http.request.method_original"]
			if tc.wantOrig == "" {
				if hasOrig {
					t.Errorf("unexpected http.request.method_original = %q for standard method %q", orig.AsString(), tc.raw)
				}
			} else if !hasOrig || orig.AsString() != tc.wantOrig {
				t.Errorf("http.request.method_original = %q (ok=%v), want %q", orig.String(), hasOrig, tc.wantOrig)
			}
		})
	}
}
