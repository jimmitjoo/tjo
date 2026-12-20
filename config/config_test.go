package config

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
)

// setEnv sets the minimum needed for Load to succeed, plus the overrides given.
func setEnv(t *testing.T, overrides map[string]string) {
	t.Helper()

	base := map[string]string{
		"APP_NAME":      "TestApp",
		"KEY":           "12345678901234567890123456789012",
		"SESSION_TYPE":  "cookie",
		"DATABASE_TYPE": "",
		"CACHE":         "",
		// Kept empty so a developer's shell cannot change the cases that
		// assert on these keys, issue #338.
		"COOKIE_PERSIST":  "",
		"COOKIE_PERSISTS": "",
	}
	for k, v := range overrides {
		base[k] = v
	}
	for k, v := range base {
		t.Setenv(k, v)
	}
}

// TestMalformedEnvValuesAreReported covers issue #16. envInt/envBool/envFloat
// discarded the strconv error and returned the default, so PORT=80O0 silently
// bound 4000 and Validate never saw the typo -- the bad value had already been
// replaced by a valid one.
func TestMalformedEnvValuesAreReported(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
		want  string
	}{
		{name: "integer with a letter", key: "PORT", value: "80O0", want: "not a valid integer"},
		{name: "non-numeric worker count", key: "JOB_WORKERS", value: "eight", want: "not a valid integer"},
		{name: "non-boolean flag", key: "DEBUG", value: "yesplease", want: "not a valid boolean"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, map[string]string{tt.key: tt.value})

			_, err := Load()
			if err == nil {
				t.Fatalf("%s=%q was accepted; a typo must not silently become the default", tt.key, tt.value)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error does not name the problem: %v", err)
			}
			if !strings.Contains(err.Error(), tt.key) {
				t.Errorf("error does not name the variable: %v", err)
			}
		})
	}
}

func TestUnsetValuesStillUseDefaults(t *testing.T) {
	setEnv(t, nil)
	os.Unsetenv("PORT")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("a clean environment should load: %v", err)
	}
	if cfg.Server.Port != 4000 {
		t.Errorf("expected the default port 4000, got %d", cfg.Server.Port)
	}
}

// TestSessionTypeValidation pins the vocabulary shared with session.InitSession.
func TestSessionTypeValidation(t *testing.T) {
	for _, valid := range []string{"cookie", "redis", "database"} {
		t.Run("accepts "+valid, func(t *testing.T) {
			overrides := map[string]string{"SESSION_TYPE": valid}
			if valid == "redis" {
				overrides["REDIS_HOST"] = "localhost:6379"
			}
			setEnv(t, overrides)

			if _, err := Load(); err != nil {
				t.Errorf("SESSION_TYPE=%s should be valid: %v", valid, err)
			}
		})
	}

	t.Run("rejects badger", func(t *testing.T) {
		setEnv(t, map[string]string{"SESSION_TYPE": "badger"})
		if _, err := Load(); err == nil {
			t.Error("SESSION_TYPE=badger was accepted, but no badger session store exists")
		}
	})
}

// TestEmptyKeyIsRefusedOutsideDebug covers issue #93. Validate checked the
// length of KEY only when it was set, so an empty one passed and urlsigner
// signed activation and password-reset links with an empty secret: anyone
// could forge them. Development keeps working without one.
func TestEmptyKeyIsRefusedOutsideDebug(t *testing.T) {
	t.Run("production", func(t *testing.T) {
		setEnv(t, map[string]string{"KEY": "", "DEBUG": "false"})
		cfg, err := Load()
		if err != nil {
			// The CLI loads this too, and `tjo make key` must run in a
			// project without a key.
			t.Fatalf("Load() = %v, want the configuration to load", err)
		}
		if err := cfg.RequireEncryptionKey(); err == nil || !strings.Contains(err.Error(), "KEY") {
			t.Fatalf("RequireEncryptionKey() = %v, want an error naming KEY", err)
		}
	})

	t.Run("debug", func(t *testing.T) {
		setEnv(t, map[string]string{"KEY": "", "DEBUG": "true"})
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.RequireEncryptionKey(); err != nil {
			t.Fatalf("RequireEncryptionKey() = %v, want no error in debug mode", err)
		}
	})
}

// TestCookiePersistSpellings covers issue #338. Config read COOKIE_PERSISTS
// while the .env template and the documentation teach COOKIE_PERSIST, so a
// project following its own template with COOKIE_PERSIST=false silently ran
// with persistence on. The documented spelling now wins; the old one stays a
// fallback for existing apps whose .env holds it.
func TestCookiePersistSpellings(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "documented spelling false", env: map[string]string{"COOKIE_PERSIST": "false"}, want: false},
		{name: "documented spelling true", env: map[string]string{"COOKIE_PERSIST": "true"}, want: true},
		{name: "legacy spelling false", env: map[string]string{"COOKIE_PERSISTS": "false"}, want: false},
		{name: "documented spelling wins over legacy", env: map[string]string{"COOKIE_PERSIST": "true", "COOKIE_PERSISTS": "false"}, want: true},
		{name: "default when unset", env: nil, want: true},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, tt.env)

			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Cookie.Persist != tt.want {
				t.Errorf("Cookie.Persist = %v, want %v", cfg.Cookie.Persist, tt.want)
			}
		})
	}
}

// TestLegacyCookiePersistsWarns covers the rest of issue #338: COOKIE_PERSISTS
// keeps working only as a fallback for existing .env files, and Load tells
// the app once per startup to rename it to the documented key.
func TestLegacyCookiePersistsWarns(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Default().Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	t.Run("legacy spelling warns", func(t *testing.T) {
		buf.Reset()
		setEnv(t, map[string]string{"COOKIE_PERSISTS": "false"})

		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Cookie.Persist != false {
			t.Errorf("Cookie.Persist = %v, want false", cfg.Cookie.Persist)
		}
		if !strings.Contains(buf.String(), "COOKIE_PERSISTS") {
			t.Errorf("warning does not name the legacy key, got %q", buf.String())
		}
		if !strings.Contains(buf.String(), "COOKIE_PERSIST") {
			t.Errorf("warning does not name the documented key, got %q", buf.String())
		}
	})

	t.Run("documented spelling does not warn", func(t *testing.T) {
		buf.Reset()
		setEnv(t, map[string]string{"COOKIE_PERSIST": "false", "COOKIE_PERSISTS": "false"})

		if _, err := Load(); err != nil {
			t.Fatal(err)
		}
		if buf.String() != "" {
			t.Errorf("no warning is due when COOKIE_PERSIST is set, got %q", buf.String())
		}
	})
}

// TestBothOTelMetricsSpellingsEnableMetrics: the framework read
// OTEL_ENABLE_METRICS and the otel module OTEL_METRICS_ENABLED, which the
// module's documentation taught. Now that the module takes what .env holds from
// this configuration, the module's spelling in .env was read by nobody.
func TestBothOTelMetricsSpellingsEnableMetrics(t *testing.T) {
	for _, key := range []string{"OTEL_ENABLE_METRICS", "OTEL_METRICS_ENABLED"} {
		t.Run(key, func(t *testing.T) {
			setEnv(t, map[string]string{"OTEL_ENABLE_METRICS": "", "OTEL_METRICS_ENABLED": "", key: "true"})
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if !cfg.OTel.EnableMetrics {
				t.Errorf("%s=true did not enable metrics", key)
			}
		})
	}
}

func TestDatabaseURLInEnvDoesNotOverrideDatabaseFields(t *testing.T) {
	setEnv(t, map[string]string{
		"DATABASE_URL":  "mysql://root:secret@platform.internal:3306/injected",
		"DATABASE_TYPE": "postgres",
		"DATABASE_HOST": "db.local",
		"DATABASE_PORT": "5432",
		"DATABASE_USER": "app",
		"DATABASE_NAME": "realdb",
	})
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Database.DSN("/srv/app")
	if strings.Contains(got, "platform.internal") || strings.Contains(got, "mysql://") {
		t.Fatalf("DATABASE_URL hijacked Database.DSN(): got %q", got)
	}
	if !strings.Contains(got, "host=db.local") || !strings.Contains(got, "dbname=realdb") {
		t.Fatalf("Database.DSN() did not use DATABASE_* fields: got %q", got)
	}
}

func TestTestDSNPreservedVerbatimInDSN(t *testing.T) {
	pgURL := "postgres://tjo:p%40ss%3A%20word@db.example:5432/app?sslmode=verify-full&sslrootcert=/ca.pem"
	cfg, err := LoadFrom(func(key string) (string, bool) {
		switch key {
		case "DATABASE_TYPE":
			return "postgres", true
		case "TJOTEST_DSN":
			return pgURL, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database.TestDSN != pgURL {
		t.Fatalf("Database.TestDSN = %q, want %q", cfg.Database.TestDSN, pgURL)
	}
	if got := cfg.Database.DSN("/srv/app"); got != pgURL {
		t.Fatalf("Database.DSN() = %q, want %q", got, pgURL)
	}
}

func TestOTelZipkinExporterRejected(t *testing.T) {
	_, err := LoadFrom(func(key string) (string, bool) {
		switch key {
		case "OTEL_ENABLED":
			return "true", true
		case "OTEL_SERVICE_NAME":
			return "myapp", true
		case "OTEL_EXPORTER":
			return "zipkin", true
		case "OTEL_ENDPOINT":
			return "http://localhost:9411/api/v2/spans", true
		default:
			return "", false
		}
	})
	if err == nil || !strings.Contains(err.Error(), "OTEL_EXPORTER") {
		t.Fatalf("LoadFrom() = %v, want invalid OTEL_EXPORTER error for removed zipkin exporter", err)
	}
}
