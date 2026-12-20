package otel_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/otel"
	gootel "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func spanAttr(attrs []attribute.KeyValue, key string) (string, bool) {
	for _, a := range attrs {
		if string(a.Key) == key {
			return a.Value.String(), true
		}
	}
	return "", false
}

func assertSpanFreeOf(t *testing.T, s sdktrace.ReadOnlySpan, forbidden ...string) {
	t.Helper()
	for _, secret := range forbidden {
		if strings.Contains(s.Name(), secret) {
			t.Errorf("span name %q leaked %q", s.Name(), secret)
		}
		if strings.Contains(s.Status().Description, secret) {
			t.Errorf("span %q status description %q leaked %q", s.Name(), s.Status().Description, secret)
		}
		for _, a := range s.Attributes() {
			if strings.Contains(a.Value.String(), secret) {
				t.Errorf("span %q attribute %s = %q leaked %q", s.Name(), a.Key, a.Value.String(), secret)
			}
		}
		for _, e := range s.Events() {
			for _, a := range e.Attributes {
				if strings.Contains(a.Value.String(), secret) {
					t.Errorf("span %q event %q attribute %s = %q leaked %q", s.Name(), e.Name, a.Key, a.Value.String(), secret)
				}
			}
		}
	}
}

// Regression (#286): request spans are named by chi's route pattern
// ("GET /posts/{id}"), record it in http.route, fall back to the HTTP method
// alone for unknown routes, and keep raw path segments out of span attributes.
func TestSpansUseRoutePatternNotRawPath(t *testing.T) {
	runCases := func(t *testing.T, handler http.Handler, recorder *tracetest.SpanRecorder) {
		t.Helper()
		cases := []struct {
			name      string
			method    string
			target    string
			wantName  string
			wantRoute string
			forbidden []string
		}{
			{
				name:      "param route",
				method:    http.MethodGet,
				target:    "/posts/42",
				wantName:  "GET /posts/{id}",
				wantRoute: "/posts/{id}",
				forbidden: []string{"/posts/42"},
			},
			{
				name:      "secret in path segment",
				method:    http.MethodGet,
				target:    "/x/super-secret-reset-token-999",
				wantName:  "GET /x/{token}",
				wantRoute: "/x/{token}",
				forbidden: []string{"super-secret-reset-token-999"},
			},
			{
				name:      "mounted subrouter",
				method:    http.MethodGet,
				target:    "/api/v1/orders/ord-777",
				wantName:  "GET /api/v1/orders/{orderID}",
				wantRoute: "/api/v1/orders/{orderID}",
				forbidden: []string{"ord-777"},
			},
			{
				name:      "unknown route falls back to method only",
				method:    http.MethodGet,
				target:    "/does-not-exist/secret-404-path",
				wantName:  "GET",
				wantRoute: "",
				forbidden: []string{"does-not-exist", "secret-404-path"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := len(recorder.Ended())
				req := httptest.NewRequest(tc.method, tc.target, nil)
				handler.ServeHTTP(httptest.NewRecorder(), req)

				ended := recorder.Ended()
				if len(ended) != before+1 {
					t.Fatalf("ended spans = %d, want %d", len(ended), before+1)
				}
				s := ended[len(ended)-1]
				if s.Name() != tc.wantName {
					t.Errorf("span name = %q, want %q", s.Name(), tc.wantName)
				}
				gotRoute, hasRoute := spanAttr(s.Attributes(), "http.route")
				if tc.wantRoute == "" {
					if hasRoute {
						t.Errorf("unknown route should not set http.route, got %q", gotRoute)
					}
				} else if !hasRoute || gotRoute != tc.wantRoute {
					t.Errorf("http.route = %q (present=%v), want %q", gotRoute, hasRoute, tc.wantRoute)
				}
				for _, rawAttr := range []string{"http.target", "http.url"} {
					if v, ok := spanAttr(s.Attributes(), rawAttr); ok {
						t.Errorf("raw path attribute %s = %q should not be exported by default", rawAttr, v)
					}
				}
				assertSpanFreeOf(t, s, tc.forbidden...)
			})
		}
	}

	t.Run("provider middleware through app router", func(t *testing.T) {
		m := otel.NewModule()
		app := newFromDotEnv(t, m, map[string]string{
			"OTEL_ENABLED": "true", "OTEL_SERVICE_NAME": "blog", "OTEL_EXPORTER": "none",
		})
		recorder := tracetest.NewSpanRecorder()
		m.Provider.TracerProvider().RegisterSpanProcessor(recorder)

		okHandler := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
		app.HTTP.Router.Get("/posts/{id}", okHandler)
		app.HTTP.Router.Get("/x/{token}", okHandler)
		app.HTTP.Router.Route("/api/v1", func(r chi.Router) {
			r.Get("/orders/{orderID}", okHandler)
		})

		runCases(t, app.HTTP.Router, recorder)
	})

	t.Run("global Middleware through chi router", func(t *testing.T) {
		recorder := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		defer tp.Shutdown(context.Background())

		prev := gootel.GetTracerProvider()
		gootel.SetTracerProvider(tp)
		t.Cleanup(func() { gootel.SetTracerProvider(prev) })

		r := chi.NewRouter()
		r.Use(otel.Middleware("standalone"))
		okHandler := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
		r.Get("/posts/{id}", okHandler)
		r.Get("/x/{token}", okHandler)
		r.Route("/api/v1", func(sr chi.Router) {
			sr.Get("/orders/{orderID}", okHandler)
		})

		runCases(t, r, recorder)
	})
}

// Regression (#286, #475): network.peer.address must report the actual socket
// peer from r.RemoteAddr and never blindly trust spoofable X-Forwarded-For or
// X-Real-IP.
func TestPeerAddrIgnoresSpoofedForwardingHeaders(t *testing.T) {
	m := otel.NewModule()
	app := newFromDotEnv(t, m, map[string]string{
		"OTEL_ENABLED": "true", "OTEL_SERVICE_NAME": "blog", "OTEL_EXPORTER": "none",
	})
	recorder := tracetest.NewSpanRecorder()
	m.Provider.TracerProvider().RegisterSpanProcessor(recorder)

	app.HTTP.Router.Get("/posts/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	cases := []struct {
		name       string
		remoteAddr string
		wantPeer   string
	}{
		{name: "ipv4 with port", remoteAddr: "10.0.0.5:54321", wantPeer: "10.0.0.5"},
		{name: "ipv6 with port", remoteAddr: "[2001:db8::1]:54321", wantPeer: "2001:db8::1"},
		{name: "bare ipv6", remoteAddr: "2001:db8::2", wantPeer: "2001:db8::2"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(recorder.Ended())
			req := httptest.NewRequest(http.MethodGet, "/posts/1", nil)
			req.RemoteAddr = tc.remoteAddr
			req.Header.Set("X-Forwarded-For", "1.2.3.4, 5.6.7.8")
			req.Header.Set("X-Real-IP", "9.9.9.9")

			app.HTTP.Router.ServeHTTP(httptest.NewRecorder(), req)

			ended := recorder.Ended()
			if len(ended) != before+1 {
				t.Fatalf("ended spans = %d, want %d", len(ended), before+1)
			}
			s := ended[len(ended)-1]
			got, ok := spanAttr(s.Attributes(), "network.peer.address")
			if !ok || got != tc.wantPeer {
				t.Errorf("network.peer.address = %q (present=%v), want %q", got, ok, tc.wantPeer)
			}
		})
	}
}

// Regression (#286): RecordError, WithSpan, WithSpanResult, and ErrorEvent
// must strip URL credentials, query strings, and fragments (for example in
// *url.Error or DSN errors) so secrets are not exported to trace collectors.
func TestRecordErrorSanitizesURLSecrets(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer tp.Shutdown(context.Background())

	prev := gootel.GetTracerProvider()
	gootel.SetTracerProvider(tp)
	t.Cleanup(func() { gootel.SetTracerProvider(prev) })

	absURLErr := &url.Error{
		Op:  "Get",
		URL: "https://admin:topsecret@api.example.com/hook?token=tok123#frag",
		Err: errors.New("connection refused"),
	}
	wrappedURLErr := fmt.Errorf("notify upstream: %w", absURLErr)
	relURLErr := &url.Error{
		Op:  "Post",
		URL: "/reset-password?token=relsecret456#step2",
		Err: errors.New("timeout"),
	}
	dsnErr := errors.New("dial failed for postgres://app:dbpass789@db.internal:5432/prod?sslmode=require")

	t.Run("RecordError", func(t *testing.T) {
		for _, err := range []error{absURLErr, wrappedURLErr, relURLErr, dsnErr} {
			ctx, span := tp.Tracer("test").Start(context.Background(), "op")
			otel.RecordError(ctx, err)
			span.End()
		}
		ended := recorder.Ended()
		if len(ended) < 4 {
			t.Fatalf("expected 4 spans, got %d", len(ended))
		}
		for _, s := range ended[len(ended)-4:] {
			assertSpanFreeOf(t, s, "topsecret", "tok123", "frag", "relsecret456", "step2", "dbpass789", "sslmode=require")
		}
		// Ensure useful diagnostic context survives sanitization.
		first := ended[len(ended)-4]
		if !strings.Contains(first.Status().Description, "api.example.com/hook") ||
			!strings.Contains(first.Status().Description, "connection refused") {
			t.Errorf("sanitized status description lost context: %q", first.Status().Description)
		}
	})

	t.Run("WithSpan preserves original return error while sanitizing span", func(t *testing.T) {
		before := len(recorder.Ended())
		gotErr := otel.WithSpan(context.Background(), "call-webhook", func(ctx context.Context) error {
			return wrappedURLErr
		})
		if !errors.Is(gotErr, absURLErr) {
			t.Fatalf("WithSpan altered returned error: %v", gotErr)
		}
		ended := recorder.Ended()
		if len(ended) != before+1 {
			t.Fatalf("ended spans = %d, want %d", len(ended), before+1)
		}
		assertSpanFreeOf(t, ended[len(ended)-1], "topsecret", "tok123", "frag")
	})

	t.Run("WithSpanResult preserves original return error while sanitizing span", func(t *testing.T) {
		before := len(recorder.Ended())
		_, gotErr := otel.WithSpanResult(context.Background(), "fetch-webhook", func(ctx context.Context) (string, error) {
			return "", absURLErr
		})
		if !errors.Is(gotErr, absURLErr) {
			t.Fatalf("WithSpanResult altered returned error: %v", gotErr)
		}
		ended := recorder.Ended()
		if len(ended) != before+1 {
			t.Fatalf("ended spans = %d, want %d", len(ended), before+1)
		}
		assertSpanFreeOf(t, ended[len(ended)-1], "topsecret", "tok123", "frag")
	})

	t.Run("ErrorEvent sanitizes exception.message", func(t *testing.T) {
		_, attrs := otel.ErrorEvent(absURLErr)
		msg, ok := spanAttr(attrs, "exception.message")
		if !ok {
			t.Fatal("ErrorEvent missing exception.message")
		}
		for _, secret := range []string{"topsecret", "tok123", "frag"} {
			if strings.Contains(msg, secret) {
				t.Errorf("ErrorEvent message %q leaked %q", msg, secret)
			}
		}
	})
}
