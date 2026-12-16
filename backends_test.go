package tjo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/email"
	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// newTestRoot is an application directory with an empty .env. Every setting a
// test depends on goes through t.Setenv instead: godotenv never overrides a
// variable that is already set and never unsets one, so a value written to
// .env here would leak into every later test in the process.
func newTestRoot(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"DATABASE_TYPE", "CACHE", "S3_BUCKET", "MINIO_SECRET", "SMS_PROVIDER", "SMTP_HOST", "MAILER_API",
		"OTEL_ENABLED", "OTEL_SERVICE_NAME", "OTEL_EXPORTER"} {
		t.Setenv(key, "")
	}
	t.Setenv("SESSION_TYPE", "cookie")
	return root
}

// providerModule is a module that hands the application a backend, the way the
// shipped ones do.
type providerModule struct {
	testModule
	provide func(*Tjo)
}

func (m *providerModule) Initialize(app any) error {
	m.provide(app.(*Tjo))
	return nil
}

// tracingModule contributes request middleware the way the otel module does.
type tracingModule struct {
	testModule
	seen []string
}

func (m *tracingModule) HTTPMiddleware() (func(http.Handler) http.Handler, error) {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.seen = append(m.seen, r.Method+" "+r.URL.Path)
			next.ServeHTTP(w, r)
		})
	}, nil
}

// nopFS and nopCache satisfy their interfaces and store nothing.
type nopFS struct{ filesystems.FS }
type nopCache struct{ cache.Cache }

// TestNewRefusesAConfiguredBackendNobodyProvides is the upgrade path for #97.
//
// The core used to construct every backend the environment described. It no
// longer imports them, so an application that upgrades without registering the
// module would otherwise start normally and find out at its first upload, which
// is the outcome this repository keeps deciding against: "misconfigured" has
// to be an error at startup, not an absence discovered in production.
func TestNewRefusesAConfiguredBackendNobodyProvides(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		register string
		provider Module
	}{
		{
			name:     "s3",
			env:      map[string]string{"S3_BUCKET": "uploads"},
			register: "s3filesystem.NewModule()",
			provider: &providerModule{testModule{name: "s3filesystem"}, func(g *Tjo) { g.Data.Files.Register("s3", nopFS{}) }},
		},
		{
			name:     "badger",
			env:      map[string]string{"CACHE": "badger"},
			register: "badgercache.NewModule()",
			provider: &providerModule{testModule{name: "badgercache"}, func(g *Tjo) { g.Data.Cache = nopCache{} }},
		},
		{
			// The core gives the application a redis cache whenever sessions
			// are in redis, so "is there a cache" is the wrong question here.
			name:     "badger beside redis sessions",
			env:      map[string]string{"CACHE": "badger", "SESSION_TYPE": "redis", "REDIS_HOST": "127.0.0.1"},
			register: "badgercache.NewModule()",
			provider: &providerModule{testModule{name: "badgercache"}, func(g *Tjo) { g.Data.Cache = nopCache{} }},
		},
		{
			name:     "email over smtp",
			env:      map[string]string{"SMTP_HOST": "smtp.example.com"},
			register: "email.NewModule()",
			provider: &testModule{name: "email"},
		},
		{
			name:     "email over an api",
			env:      map[string]string{"MAILER_API": "mailgun"},
			register: "email.NewModule()",
			provider: &testModule{name: "email"},
		},
		{
			name:     "tracing",
			env:      map[string]string{"OTEL_ENABLED": "true", "OTEL_SERVICE_NAME": "orders", "OTEL_EXPORTER": "none"},
			register: "otel.NewModule()",
			provider: &tracingModule{testModule: testModule{name: "otel"}},
		},
		{
			name:     "sms",
			env:      map[string]string{"SMS_PROVIDER": "twilio"},
			register: "sms.NewModule()",
			provider: &testModule{name: "sms"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTestRoot(t)
			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			err := (&Tjo{}).New(root)
			if err == nil {
				t.Fatalf("%v is set and no module provides it, but New succeeded", tt.env)
			}
			if !strings.Contains(err.Error(), tt.register) {
				t.Errorf("the error does not say what to register: %v", err)
			}

			if err := (&Tjo{}).New(root, tt.provider); err != nil {
				t.Errorf("New failed although a module provided the backend: %v", err)
			}
		})
	}
}

// TestNewStartsWithTheMinIOSettingsEveryEnvShips is why MinIO is a warning and
// S3 is an error. The generated .env carried live MINIO_* values for years, so
// MINIO_SECRET being set says nothing about whether the application stores
// files there, and refusing to start would break every existing application
// that never did.
func TestNewStartsWithTheMinIOSettingsEveryEnvShips(t *testing.T) {
	root := newTestRoot(t)
	t.Setenv("MINIO_SECRET", "password")

	if err := (&Tjo{}).New(root); err != nil {
		t.Errorf("New failed on the MinIO settings every generated .env contains: %v", err)
	}
}

// TestEmailModuleIsConfiguredFromDotEnv runs the real module through the real
// New, with the setting arriving the way it does in an application: from .env,
// which New loads after the module has been constructed.
//
// The module's own tests imitate that order. This one does not imitate it, and
// is here because the bug it guards was invisible from inside either package:
// the module passed its tests and the core passed its own, and together they
// produced a mailer with no host.
func TestEmailModuleIsConfiguredFromDotEnv(t *testing.T) {
	root := newTestRoot(t)

	// Unset rather than emptied, or godotenv will not load it, and unset again
	// afterwards, or it stays in the process for every later test.
	os.Unsetenv("SMTP_HOST")
	t.Cleanup(func() { os.Unsetenv("SMTP_HOST") })

	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("SMTP_HOST=smtp.dotenv.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	module := email.NewModule()
	app := &Tjo{}
	if err := app.New(root, module); err != nil {
		t.Fatal(err)
	}
	defer app.Shutdown(context.Background())

	if module.Mail == nil || module.Mail.Host != "smtp.dotenv.example" {
		t.Errorf("mailer = %+v, want the host .env configured", module.Mail)
	}
	if !module.IsConfigured() {
		t.Error("the module reports itself unconfigured")
	}
}

// TestTracingWrapsTheRequestsTheRouterRejects is the order, tested through the
// router, and with the real module.
//
// Tracing used to be mounted by the core, first, from a provider the core
// built. As a module it is initialised last, after the router exists, and a
// router takes no middleware once it has routes. Mounting it from Initialize
// would have worked and put it innermost, behind the session and CSRF layers,
// where every request they turn away disappears from the traces. A rejected
// request is exactly the one worth a span.
func TestTracingWrapsTheRequestsTheRouterRejects(t *testing.T) {
	root := newTestRoot(t)
	t.Setenv("OTEL_ENABLED", "true")
	t.Setenv("OTEL_SERVICE_NAME", "orders")
	t.Setenv("OTEL_EXPORTER", "none")

	module := otel.NewModule()
	app := &Tjo{}
	if err := app.New(root, module); err != nil {
		t.Fatal(err)
	}
	defer app.Shutdown(context.Background())

	if module.Provider == nil {
		t.Fatal("the module has no provider after New")
	}
	recorder := tracetest.NewSpanRecorder()
	module.Provider.TracerProvider().RegisterSpanProcessor(recorder)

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

// TestNewRefusesAnOTelModuleThatCannotTrace is new core with an old module. An
// otel module from before the hook existed registers, initialises, and
// installs nothing, and the application would run untraced without a word.
func TestNewRefusesAnOTelModuleThatCannotTrace(t *testing.T) {
	root := newTestRoot(t)

	err := (&Tjo{}).New(root, &testModule{name: "otel"})
	if err == nil {
		t.Fatal("an otel module with no HTTPMiddleware was accepted")
	}
	if !strings.Contains(err.Error(), "github.com/jimmitjoo/tjo/otel") {
		t.Errorf("the error does not say what to upgrade: %v", err)
	}
}

// TestDisabledTracingNeedsNoCollector is the otel module left registered in an
// environment that does not trace, which is how a module is used: registered
// once in code, switched by the environment. The module built its provider
// whenever a service name was set, so a development machine with
// OTEL_SERVICE_NAME and no collector failed validation for an endpoint it was
// never going to contact. The core it replaced only looked when OTEL_ENABLED
// was set.
func TestDisabledTracingNeedsNoCollector(t *testing.T) {
	root := newTestRoot(t)
	t.Setenv("OTEL_SERVICE_NAME", "orders")
	t.Setenv("OTEL_ENDPOINT", "")

	module := otel.NewModule()
	app := &Tjo{}
	if err := app.New(root, module); err != nil {
		t.Fatalf("tracing is off and New failed anyway: %v", err)
	}
	defer app.Shutdown(context.Background())

	if module.IsEnabled() {
		t.Error("OTEL_ENABLED is unset and the module reports tracing enabled")
	}
}
