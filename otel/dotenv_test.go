package otel_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/otel"
)

// newFromDotEnv builds an application whose settings are only in .env, with
// the module constructed first, as an application does: app.New(path,
// otel.NewModule()). godotenv does not override a variable that is already
// set, so every key is made absent first and restored afterwards.
func newFromDotEnv(t *testing.T, module tjo.Module, dotenv map[string]string) *tjo.Tjo {
	t.Helper()
	base := map[string]string{
		"APP_NAME": "dotenv", "DEBUG": "false", "KEY": "12345678901234567890123456789012",
		"SESSION_TYPE": "cookie", "COOKIE_NAME": "t", "DATABASE_TYPE": "", "CACHE": "",
	}
	var lines []string
	for k, v := range dotenv {
		t.Setenv(k, "")
		os.Unsetenv(k)
		lines = append(lines, k+"="+v)
	}
	for k, v := range base {
		t.Setenv(k, v)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for k := range dotenv {
			os.Unsetenv(k)
		}
	})

	app := &tjo.Tjo{}
	if err := app.New(dir, module); err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = app.Shutdown(context.Background()) })
	return app
}

// TestModuleUsesSettingsFromDotEnv: NewModule ran before New loaded .env, so
// with OTEL_* only in .env the module found no service name, did nothing, and
// New then refused the configuration for lacking the module it had.
func TestModuleUsesSettingsFromDotEnv(t *testing.T) {
	app := newFromDotEnv(t, otel.NewModule(), map[string]string{
		"OTEL_ENABLED": "true", "OTEL_SERVICE_NAME": "svc", "OTEL_EXPORTER": "none",
	})
	if app.Logging.Tracer == nil {
		t.Error("no tracer, although OTEL_ENABLED=true in .env and the module is registered")
	}
}
