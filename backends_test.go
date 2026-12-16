package tjo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/email"
	"github.com/jimmitjoo/tjo/filesystems"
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
	for _, key := range []string{"DATABASE_TYPE", "CACHE", "S3_BUCKET", "MINIO_SECRET", "SMS_PROVIDER", "SMTP_HOST", "MAILER_API"} {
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
		module   string
		provide  func(*Tjo)
	}{
		{
			name:     "s3",
			env:      map[string]string{"S3_BUCKET": "uploads"},
			register: "s3filesystem.NewModule()",
			module:   "s3filesystem",
			provide:  func(g *Tjo) { g.Data.Files.Register("s3", nopFS{}) },
		},
		{
			name:     "badger",
			env:      map[string]string{"CACHE": "badger"},
			register: "badgercache.NewModule()",
			module:   "badgercache",
			provide:  func(g *Tjo) { g.Data.Cache = nopCache{} },
		},
		{
			name:     "email over smtp",
			env:      map[string]string{"SMTP_HOST": "smtp.example.com"},
			register: "email.NewModule()",
			module:   "email",
			provide:  func(*Tjo) {},
		},
		{
			name:     "email over an api",
			env:      map[string]string{"MAILER_API": "mailgun"},
			register: "email.NewModule()",
			module:   "email",
			provide:  func(*Tjo) {},
		},
		{
			name:     "sms",
			env:      map[string]string{"SMS_PROVIDER": "twilio"},
			register: "sms.NewModule()",
			module:   "sms",
			provide:  func(*Tjo) {},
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

			provider := &providerModule{testModule: testModule{name: tt.module}, provide: tt.provide}
			if err := (&Tjo{}).New(root, provider); err != nil {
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
