package tjo_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo"
)

type discardResponseWriter struct {
	header http.Header
	code   int
}

func newDiscardResponseWriter() *discardResponseWriter {
	return &discardResponseWriter{header: make(http.Header, 16)}
}

func (w *discardResponseWriter) reset() {
	clear(w.header)
	w.code = 0
}

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) WriteHeader(code int)        { w.code = code }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

func newBenchApp(b *testing.B) *tjo.Tjo {
	b.Helper()
	dir := b.TempDir()
	app := &tjo.Tjo{}
	env := map[string]string{
		"APP_NAME":     "bench",
		"DEBUG":        "false",
		"LOG_LEVEL":    "fatal",
		"PORT":         "4000",
		"SERVER_NAME":  "localhost",
		"SESSION_TYPE": "cookie",
		"KEY":          "0123456789abcdef0123456789abcdef",
	}
	app.Env = func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
	if err := app.New(dir); err != nil {
		b.Fatalf("app.New: %v", err)
	}
	app.HTTP.Router.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pong"))
	})
	app.HTTP.Router.Get("/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(id))
	})
	return app
}

// BenchmarkTjoRoutingDefaultStack measures a GET request through tjo's full
// default middleware stack (request ID, real IP, logging, recoverer, security
// headers, CORS, session load, cross-origin protection, CSRF, body cap).
func BenchmarkTjoRoutingDefaultStack(b *testing.B) {
	app := newBenchApp(b)
	router := app.HTTP.Router
	req := httptest.NewRequest(http.MethodGet, "http://localhost/ping", nil)
	rw := newDiscardResponseWriter()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rw.reset()
		router.ServeHTTP(rw, req)
		if rw.code != http.StatusOK {
			b.Fatalf("status = %d, want 200", rw.code)
		}
	}
}

// BenchmarkTjoRoutingParam measures parameterized chi routing (/users/{id})
// through tjo's full default middleware stack.
func BenchmarkTjoRoutingParam(b *testing.B) {
	app := newBenchApp(b)
	router := app.HTTP.Router
	req := httptest.NewRequest(http.MethodGet, "http://localhost/users/42", nil)
	rw := newDiscardResponseWriter()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rw.reset()
		router.ServeHTTP(rw, req)
		if rw.code != http.StatusOK {
			b.Fatalf("status = %d, want 200", rw.code)
		}
	}
}
