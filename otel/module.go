package otel

import (
	"context"
	"os"
	"strconv"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
)

// Module implements the tjo.Module interface for OpenTelemetry functionality.
// Use this to opt-in to distributed tracing in your application.
//
// Example:
//
//	app, err := tjo.New(rootPath, tjo.WithModules(otel.NewModule(
//	    otel.WithServiceName("my-app"),
//	    otel.WithOTLPExporter("localhost:4317"),
//	)))
//
//	// Later, use the provider:
//	if otelModule := app.Modules.Get("otel"); otelModule != nil {
//	    provider := otelModule.(*otel.Module).Provider
//	    ctx, span := provider.Tracer().Start(ctx, "my-operation")
//	    defer span.End()
//	}
type Module struct {
	Provider *Provider
	config   Config
}

// ModuleOption is a function that configures the OTel module
type ModuleOption func(*Module)

// NewModule creates a new OpenTelemetry module with default configuration from environment.
func NewModule(opts ...ModuleOption) *Module {
	// Parse sample ratio
	sampleRatio := 1.0
	if ratio := os.Getenv("OTEL_SAMPLE_RATIO"); ratio != "" {
		if parsed, err := strconv.ParseFloat(ratio, 64); err == nil {
			sampleRatio = parsed
		}
	}

	m := &Module{
		config: Config{
			ServiceName:    os.Getenv("OTEL_SERVICE_NAME"),
			ServiceVersion: os.Getenv("OTEL_SERVICE_VERSION"),
			Environment:    os.Getenv("OTEL_ENVIRONMENT"),
			Endpoint:       os.Getenv("OTEL_ENDPOINT"),
			Exporter:       ExporterType(os.Getenv("OTEL_EXPORTER")),
			Insecure:       os.Getenv("OTEL_INSECURE") == "true",
			EnableTracing:  os.Getenv("OTEL_ENABLED") == "true",
			// OTEL_ENABLE_METRICS is the framework's spelling; the module used
			// to read only its own, OTEL_METRICS_ENABLED.
			EnableMetrics: os.Getenv("OTEL_ENABLE_METRICS") == "true" || os.Getenv("OTEL_METRICS_ENABLED") == "true",
			SampleRatio:   sampleRatio,
		},
	}

	// Set sampler from environment
	switch os.Getenv("OTEL_SAMPLER") {
	case "always":
		m.config.Sampler = SamplerAlways
	case "never":
		m.config.Sampler = SamplerNever
	case "ratio":
		m.config.Sampler = SamplerRatio
	case "parent":
		m.config.Sampler = SamplerParentBased
	}

	for _, opt := range opts {
		opt(m)
	}

	return m
}

// WithConfig sets the full configuration
func WithConfig(cfg Config) ModuleOption {
	return func(m *Module) {
		m.config = cfg
	}
}

// WithServiceName sets the service name for traces
func WithServiceName(name string) ModuleOption {
	return func(m *Module) {
		m.config.ServiceName = name
	}
}

// WithServiceVersion sets the service version for traces
func WithServiceVersion(version string) ModuleOption {
	return func(m *Module) {
		m.config.ServiceVersion = version
	}
}

// WithEnvironment sets the deployment environment
func WithEnvironment(env string) ModuleOption {
	return func(m *Module) {
		m.config.Environment = env
	}
}

// WithOTLPExporter configures OTLP export to the given endpoint
func WithOTLPExporter(endpoint string, insecure bool) ModuleOption {
	return func(m *Module) {
		m.config.Exporter = ExporterOTLP
		m.config.Endpoint = endpoint
		m.config.Insecure = insecure
		m.config.EnableTracing = true
	}
}

// WithAlwaysSample configures the always-sample strategy
func WithAlwaysSample() ModuleOption {
	return func(m *Module) {
		m.config.Sampler = SamplerAlways
	}
}

// WithRatioSample configures ratio-based sampling
func WithRatioSample(ratio float64) ModuleOption {
	return func(m *Module) {
		m.config.Sampler = SamplerRatio
		m.config.SampleRatio = ratio
	}
}

// Name returns the module identifier
func (m *Module) Name() string {
	return "otel"
}

// Initialize creates the OpenTelemetry provider when tracing or metrics are
// enabled. With tracing it becomes app.Logging.Tracer, which the router wraps
// every request in. With metrics it exports app.Logging.Metrics, unless the
// configuration names another registry.
//
// NewModule reads OTEL_* when it is called, which is as an argument to tjo.WithModules,
// before New has loaded .env. Settings it did not find come from the
// application's configuration, loaded after .env.
func (m *Module) Initialize(app *tjo.Tjo) error {
	if app != nil && app.Config != nil {
		m.fillFrom(app.Config.OTel)
	}

	// A service name alone is not consent to trace. Building the provider
	// for it built an exporter too, so an application with tracing off and
	// no collector failed New over an endpoint it never meant to use.
	//
	// Each signal has its own consent: OTEL_ENABLED (or EnableTracing) for
	// tracing, OTEL_ENABLE_METRICS (or EnableMetrics) for metrics. Metrics
	// alone build a provider that does not trace (#325).
	if (!m.config.EnableTracing && !m.config.EnableMetrics) || m.config.ServiceName == "" {
		return nil
	}

	cfg := m.config
	if !cfg.EnableTracing {
		cfg.DisableTracing = true
	}
	if cfg.EnableMetrics && cfg.MetricRegistry == nil && app != nil && app.Logging != nil {
		cfg.MetricRegistry = app.Logging.Metrics
	}

	provider, err := New(cfg)
	if err != nil {
		return err
	}

	m.Provider = provider
	if provider.IsEnabled() && app != nil {
		app.Logging.Tracer = provider
	}
	return nil
}

var (
	_ tjo.Module = (*Module)(nil)
	_ tjo.Tracer = (*Provider)(nil)
)

// Shutdown gracefully stops the OpenTelemetry provider, flushing pending spans.
func (m *Module) Shutdown(ctx context.Context) error {
	if m.Provider != nil {
		return m.Provider.Shutdown(ctx)
	}
	return nil
}

// IsEnabled returns true if tracing is enabled and configured
func (m *Module) IsEnabled() bool {
	return m.Provider != nil && m.Provider.IsEnabled()
}

// fillFrom completes the module's settings from the framework's OTEL_*
// configuration. What NewModule or an option set wins; what it left blank,
// because the value was only in .env, is taken from c.
func (m *Module) fillFrom(c config.OTelConfig) {
	cfg := &m.config
	cfg.ServiceName = or(cfg.ServiceName, c.ServiceName)
	cfg.ServiceVersion = or(cfg.ServiceVersion, c.ServiceVersion)
	cfg.Environment = or(cfg.Environment, c.Environment)
	// Insecure belongs to the endpoint: taken from c only with the endpoint,
	// so WithOTLPExporter(endpoint, false) keeps TLS whatever OTEL_INSECURE
	// says.
	if cfg.Endpoint == "" {
		cfg.Endpoint = c.Endpoint
		cfg.Insecure = c.Insecure
	}
	if cfg.Exporter == "" {
		cfg.Exporter = ExporterType(c.Exporter)
	}
	cfg.EnableTracing = cfg.EnableTracing || c.Enabled
	cfg.EnableMetrics = cfg.EnableMetrics || c.EnableMetrics
	if cfg.Sampler == "" {
		switch c.Sampler {
		case "never":
			cfg.Sampler = SamplerNever
		case "ratio":
			cfg.Sampler = SamplerRatio
			cfg.SampleRatio = c.SampleRatio
		case "parent":
			cfg.Sampler = SamplerParentBased
		default:
			cfg.Sampler = SamplerAlways
		}
	}
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
