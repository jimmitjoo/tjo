package sms_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/sms"
)

// newFromDotEnv builds an application whose settings are only in .env, with
// the module constructed first, as an application does: app.New(path,
// sms.NewModule()). godotenv does not override a variable that is already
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

	app, err := tjo.New(dir, tjo.WithModules(module))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = app.Shutdown(context.Background()) })
	return app
}

// TestModuleUsesCredentialsFromDotEnv: NewModule ran before New loaded .env,
// so with the credentials only in .env the provider was built with blank ones.
func TestModuleUsesCredentialsFromDotEnv(t *testing.T) {
	module := sms.NewModule()
	newFromDotEnv(t, module, map[string]string{
		"SMS_PROVIDER": "twilio", "TWILIO_ACCOUNT_SID": "sid", "TWILIO_API_KEY": "key",
		"TWILIO_API_SECRET": "secret", "TWILIO_FROM_NUMBER": "+46700000000",
	})
	twilio, ok := module.Provider.(*sms.Twilio)
	if !ok || twilio.AccountSid != "sid" || twilio.APIKey != "key" {
		t.Errorf("provider = %#v, want Twilio with the credentials from .env", module.Provider)
	}
}
