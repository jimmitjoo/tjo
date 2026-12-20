package otel_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/logging"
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

	app, err := tjo.New(dir, tjo.WithModules(module))
	if err != nil {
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

// TestModuleWithTracingOffNeedsNoCollector: Initialize built a provider, and
// with it an exporter, whenever it had a service name, whether or not tracing
// was enabled. A service name with OTEL_ENABLED=false and no collector
// endpoint stopped New with "Endpoint is required when exporter is enabled".
func TestModuleWithTracingOffNeedsNoCollector(t *testing.T) {
	for name, module := range map[string]func() *otel.Module{
		"OTEL_SERVICE_NAME": func() *otel.Module { return otel.NewModule() },
		"WithServiceName":   func() *otel.Module { return otel.NewModule(otel.WithServiceName("svc")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_SERVICE_NAME", "svc")
			t.Setenv("OTEL_ENABLED", "false")
			t.Setenv("OTEL_EXPORTER", "")
			t.Setenv("OTEL_ENDPOINT", "")

			m := module()
			app := newFromDotEnv(t, m, nil)
			if app.Logging.Tracer != nil || m.Provider != nil {
				t.Error("tracing is off, but the module built a tracer")
			}
		})
	}
}

// TestModuleEnabledOnlyInDotEnv: the module fell back to the application's
// configuration only when it had no service name of its own. With
// OTEL_SERVICE_NAME in the process environment and OTEL_ENABLED=true only in
// .env, it kept its own settings, which had tracing off and no exporter, and
// New failed on the missing collector endpoint.
func TestModuleEnabledOnlyInDotEnv(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "svc")
	t.Setenv("OTEL_EXPORTER", "")
	t.Setenv("OTEL_ENDPOINT", "")

	m := otel.NewModule()
	app := newFromDotEnv(t, m, map[string]string{"OTEL_ENABLED": "true", "OTEL_EXPORTER": "none"})
	if app.Logging.Tracer == nil {
		t.Error("no tracer, although OTEL_ENABLED=true in .env and the module is registered")
	}
}

// TestAnOptionOutranksTheEnvironmentOnTLS: completing the module's settings
// from the configuration OR'ed the insecure flag, so
// WithOTLPExporter(endpoint, false) with OTEL_INSECURE=true in the environment
// exported spans without TLS, against what the code asked for.
func TestAnOptionOutranksTheEnvironmentOnTLS(t *testing.T) {
	t.Setenv("OTEL_INSECURE", "true")
	t.Setenv("OTEL_ENABLED", "false")

	m := otel.NewModule(otel.WithServiceName("svc"), otel.WithOTLPExporter("collector.example:4317", false))
	newFromDotEnv(t, m, nil)
	if m.Provider == nil {
		t.Fatal("no provider, although the exporter option enables tracing")
	}
	if m.Provider.Config().Insecure {
		t.Error("the exporter option asked for TLS and the provider exports without it")
	}
}

// TestModuleExportsMetricsWithoutTracing: OTEL_ENABLE_METRICS is consent to
// export metrics, and only that (#325). Before, the module built nothing
// without OTEL_ENABLED, and the flag was read and never used.
func TestModuleExportsMetricsWithoutTracing(t *testing.T) {
	m := otel.NewModule()
	app := newFromDotEnv(t, m, map[string]string{
		"OTEL_ENABLE_METRICS": "true", "OTEL_SERVICE_NAME": "svc", "OTEL_EXPORTER": "none",
	})
	if m.Provider == nil || !m.Provider.MetricsEnabled() {
		t.Fatal("OTEL_ENABLE_METRICS=true built no meter provider")
	}
	if app.Logging.Tracer != nil || m.Provider.IsEnabled() {
		t.Error("OTEL_ENABLE_METRICS alone turned tracing on")
	}
	if m.Provider.Config().MetricRegistry != app.Logging.Metrics {
		t.Error("the module does not export app.Logging.Metrics")
	}
}

// TestModuleTracingAloneExportsNoMetrics: OTEL_ENABLED is not consent to
// export metrics.
func TestModuleTracingAloneExportsNoMetrics(t *testing.T) {
	m := otel.NewModule()
	app := newFromDotEnv(t, m, map[string]string{
		"OTEL_ENABLED": "true", "OTEL_SERVICE_NAME": "svc", "OTEL_EXPORTER": "none",
	})
	if app.Logging.Tracer == nil || m.Provider.MetricsEnabled() {
		t.Errorf("tracer %v, metrics %v: want tracing only", app.Logging.Tracer != nil, m.Provider.MetricsEnabled())
	}
}

// TestModuleKeepsAnExplicitMetricRegistry: a registry the configuration
// names is the one exported, not app.Logging.Metrics.
func TestModuleKeepsAnExplicitMetricRegistry(t *testing.T) {
	own := logging.NewMetricRegistry()
	m := otel.NewModule(otel.WithConfig(otel.Config{
		ServiceName: "svc", Exporter: otel.ExporterNone, EnableMetrics: true, MetricRegistry: own,
	}))
	newFromDotEnv(t, m, nil)
	if m.Provider == nil || m.Provider.Config().MetricRegistry != own {
		t.Error("the module replaced the configured registry")
	}
}
