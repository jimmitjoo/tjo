package tjo

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jimmitjoo/tjo/logging"
)

// TestPackagesLogThroughTheStructuredLogger guards issue #135. After v0.16.0 a
// fresh app still wrote plain lines next to its JSON ones: jobs, websocket,
// render and the other packages that never see LoggingService called the
// standard log package, and debug mode mounted chi's request logger, which
// prints its own format. A log shipper parsing JSON lines dropped all of them,
// job worker failures included.
//
// Packages log through log/slog, which the app points at its Logger, so they
// need no import of the logging package and keep their levels.
func TestPackagesLogThroughTheStructuredLogger(t *testing.T) {
	prevSlog := slog.Default()
	var plain bytes.Buffer
	log.SetOutput(&plain)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags)
	})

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
		"APP_NAME":        "PackageLogApp",
		"KEY":             "12345678901234567890123456789012",
		"DEBUG":           "true",
		"PORT":            "4000",
		"SESSION_TYPE":    "cookie",
		"COOKIE_NAME":     "tjo",
		"COOKIE_LIFETIME": "1440",
		"DATABASE_TYPE":   "",
		"CACHE":           "",
		"LOG_FORMAT":      "json",
		"LOG_LEVEL":       "info",
	} {
		t.Setenv(k, v)
	}

	g := &Tjo{}
	if err := g.New(t.TempDir()); err != nil {
		_ = wPipe.Close()
		<-done
		t.Fatalf("New() failed: %v", err)
	}

	g.HTTP.Router.Get("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	g.HTTP.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))

	// What a package such as jobs or websocket does.
	log.Printf("package line %d", 7)
	slog.Error("job failed", "job", "j1")

	_ = g.Shutdown(context.Background())
	_ = wPipe.Close()
	<-done

	if plain.Len() > 0 {
		t.Errorf("plain lines written through the standard log package:\n%s", plain.String())
	}

	var sawPackage, sawFailure, sawRequest bool
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var entry logging.LogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Errorf("non-JSON line on stdout: %q", line)
			continue
		}
		switch {
		case entry.Message == "package line 7":
			sawPackage = entry.Level == "INFO"
		case entry.Message == "job failed":
			sawFailure = entry.Level == "ERROR" && entry.Fields["job"] == "j1"
		case entry.Message == "HTTP request completed" && entry.Fields["path"] == "/ping":
			sawRequest = true
		}
	}
	if !sawPackage {
		t.Errorf("no INFO entry for a log.Printf line; stdout:\n%s", out.String())
	}
	if !sawFailure {
		t.Errorf("no ERROR entry with field job=j1 for slog.Error; stdout:\n%s", out.String())
	}
	if !sawRequest {
		t.Errorf("no structured request entry for GET /ping; stdout:\n%s", out.String())
	}

	// chi's middleware.Logger writes to the os.Stdout it saw at package init,
	// which the capture above cannot see, so check that it is not mounted. The
	// metrics middleware already logs every request with its request ID.
	for _, mw := range g.HTTP.Router.Middlewares() {
		if reflect.ValueOf(mw).Pointer() == reflect.ValueOf(middleware.Logger).Pointer() {
			t.Error("debug mode mounts chi's middleware.Logger, which prints plain lines")
		}
	}
}

// TestDeprecatedStdLoggersRouteThroughStructuredLogger guards issue #110:
// LoggingService.Error and LoggingService.Info remain for backwards
// compatibility with handlers generated before v0.16.0, and both must route
// through LoggingService.Logger as structured entries at ERROR / INFO level.
func TestDeprecatedStdLoggersRouteThroughStructuredLogger(t *testing.T) {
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
		"APP_NAME":        "CompatLogApp",
		"KEY":             "12345678901234567890123456789012",
		"DEBUG":           "false",
		"PORT":            "4000",
		"SESSION_TYPE":    "cookie",
		"COOKIE_NAME":     "tjo",
		"COOKIE_LIFETIME": "1440",
		"DATABASE_TYPE":   "",
		"CACHE":           "",
		"LOG_FORMAT":      "json",
		"LOG_LEVEL":       "info",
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

	g.Logging.Error.Println("legacy error message")
	g.Logging.Info.Println("legacy info message")

	_ = wPipe.Close()
	<-done

	var sawError, sawInfo bool
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var entry logging.LogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("non-JSON log line emitted on stdout: %v\nline: %q", err, line)
		}
		if entry.Message == "legacy error message" {
			if entry.Level != "ERROR" || entry.Service != "CompatLogApp" {
				t.Errorf("legacy error entry = %+v, want level=ERROR service=CompatLogApp", entry)
			}
			sawError = true
		}
		if entry.Message == "legacy info message" {
			if entry.Level != "INFO" || entry.Service != "CompatLogApp" {
				t.Errorf("legacy info entry = %+v, want level=INFO service=CompatLogApp", entry)
			}
			sawInfo = true
		}
	}

	if !sawError {
		t.Errorf("did not find structured ERROR entry from Logging.Error.Println; raw output:\n%s", out.String())
	}
	if !sawInfo {
		t.Errorf("did not find structured INFO entry from Logging.Info.Println; raw output:\n%s", out.String())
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
