package tjo

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/logging"
)

// TestLoggingServiceHasSingleLoggerField guards issue #110: LoggingService
// used to carry legacy *log.Logger Info and Error fields alongside Logger,
// splitting log output across two formats and destinations.
func TestLoggingServiceHasSingleLoggerField(t *testing.T) {
	rt := reflect.TypeOf(LoggingService{})

	if _, ok := rt.FieldByName("Info"); ok {
		t.Error("LoggingService still has legacy Info field")
	}
	if _, ok := rt.FieldByName("Error"); ok {
		t.Error("LoggingService still has legacy Error field")
	}

	loggerField, ok := rt.FieldByName("Logger")
	if !ok {
		t.Fatal("LoggingService is missing Logger field")
	}
	if loggerField.Type != reflect.TypeOf((*logging.Logger)(nil)) {
		t.Errorf("LoggingService.Logger has type %v, want *logging.Logger", loggerField.Type)
	}
}

// TestTjoGoHasNoDualLoggerFallback guards issue #110: tjo.go used to branch
// on `if g.Logging.Logger != nil { ... } else { g.Logging.Info/Error... }`
// and create legacy stdlib loggers in startLoggers.
func TestTjoGoHasNoDualLoggerFallback(t *testing.T) {
	src, err := os.ReadFile("tjo.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)

	if strings.Contains(text, "g.Logging.Logger != nil") {
		t.Error("tjo.go still contains dual-logger fallback branches (g.Logging.Logger != nil)")
	}
	if strings.Contains(text, "startLoggers") {
		t.Error("tjo.go still contains legacy startLoggers")
	}
}

// TestSessionLoadDoesNotLogNoise guards issue #110: SessionLoad used to print
// "SessionLoad called" on setup/routing.
func TestSessionLoadDoesNotLogNoise(t *testing.T) {
	// Capture os.Stdout because the legacy info logger wrote directly to stdout.
	origStdout := os.Stdout
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wPipe
	defer func() { os.Stdout = origStdout }()

	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = out.ReadFrom(rPipe)
		close(done)
	}()

	for k, v := range map[string]string{
		"APP_NAME":        "NoiseTest",
		"KEY":             "12345678901234567890123456789012",
		"DEBUG":           "false",
		"PORT":            "4000",
		"SESSION_TYPE":    "cookie",
		"COOKIE_NAME":     "tjo",
		"COOKIE_LIFETIME": "1440",
		"DATABASE_TYPE":   "",
		"CACHE":           "",
	} {
		t.Setenv(k, v)
	}

	g := &Tjo{}
	if err := g.New(t.TempDir()); err != nil {
		_ = wPipe.Close()
		<-done
		t.Fatalf("New() failed: %v", err)
	}
	defer g.Shutdown(context.Background())

	g.HTTP.Router.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	g.HTTP.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))

	_ = wPipe.Close()
	<-done

	if strings.Contains(out.String(), "SessionLoad called") {
		t.Errorf("SessionLoad emitted noisy log line:\n%s", out.String())
	}
}

// TestMigrationsGoDoesNotUseGlobalLog ensures migrations.go does not fall back
// to the global stdlib log package.
func TestMigrationsGoDoesNotUseGlobalLog(t *testing.T) {
	src, err := os.ReadFile("migrations.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "log.Println") {
		t.Error("migrations.go still calls global log.Println")
	}
}

// TestHTTPServerErrorLogRoutesThroughStructuredLogger verifies that
// LoggingService.ErrorLog() returns a *log.Logger that forwards http.Server
// error output into LoggingService.Logger as structured JSON entries.
func TestHTTPServerErrorLogRoutesThroughStructuredLogger(t *testing.T) {
	var buf bytes.Buffer
	g := &Tjo{
		Logging: &LoggingService{
			Logger: logging.New(logging.Config{
				Level:      logging.ErrorLevel,
				Writer:     &buf,
				Service:    "errorlog-test",
				EnableJSON: true,
			}),
		},
	}

	srv := &http.Server{ErrorLog: g.Logging.ErrorLog()}
	if srv.ErrorLog == nil {
		t.Fatal("ErrorLog() returned nil when Logger is configured")
	}

	srv.ErrorLog.Println("http: panic serving 127.0.0.1: boom")

	var entry logging.LogEntry
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("ErrorLog output is not structured JSON: %v\nraw: %s", err, buf.String())
	}
	if entry.Level != "ERROR" {
		t.Errorf("level = %q, want ERROR", entry.Level)
	}
	if entry.Service != "errorlog-test" {
		t.Errorf("service = %q, want errorlog-test", entry.Service)
	}
	if entry.Message != "http: panic serving 127.0.0.1: boom" {
		t.Errorf("message = %q, want %q", entry.Message, "http: panic serving 127.0.0.1: boom")
	}

	if (&LoggingService{}).ErrorLog() != nil {
		t.Error("expected nil ErrorLog when Logger is nil")
	}
	if (*LoggingService)(nil).ErrorLog() != nil {
		t.Error("expected nil ErrorLog on nil LoggingService")
	}
}
