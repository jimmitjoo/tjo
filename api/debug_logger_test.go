package api

import (
	"bytes"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5/middleware"
)

func TestDebugLoggerOmitsQueryString(t *testing.T) {
	const (
		secret = "api-debug-secret-token-999"
		target = "/reset?token=" + secret + "&code=oauth-secret-888"
	)

	var stdBuf bytes.Buffer
	origChiLogger := middleware.DefaultLogger
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{
		Logger:  log.New(&stdBuf, "", 0),
		NoColor: true,
	})
	t.Cleanup(func() { middleware.DefaultLogger = origChiLogger })

	var slogBuf bytes.Buffer
	origSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&slogBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(origSlog) })

	a := New(&APIConfig{
		Version: "v1",
		Debug:   true,
	})
	a.Router.Get("/reset", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.RequestURI = target
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	// Capture both chi's DefaultLogger (old path) and slog.Default (new path).
	combined := stdBuf.String() + "\n" + slogBuf.String()
	if !strings.Contains(combined, "/reset") {
		t.Fatalf("expected debug request log to record /reset, got:\nstd: %s\nslog: %s", stdBuf.String(), slogBuf.String())
	}
	for _, s := range []string{secret, "oauth-secret-888", "?"} {
		if strings.Contains(combined, s) {
			t.Errorf("API debug logger leaked %q into logs:\nstd: %s\nslog: %s", s, stdBuf.String(), slogBuf.String())
		}
	}
}
