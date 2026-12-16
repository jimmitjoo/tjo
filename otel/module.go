package otel

import (
	"context"
	"net/http"
	"os"
	"strconv"
)

// Module implements the tjo.Module interface for OpenTelemetry functionality.
// Use this to opt-in to distributed tracing in your application.
//
// Example:
//
//	app := tjo.Tjo{}
//	app.New(rootPath, otel.NewModule(
//	    otel.WithServiceName("my-app"),
//	    otel.WithOTLPExporter("localhost:4317"),
//	))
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
	opts     []ModuleOption
}

// ModuleOption is a function that configures the OTel module
type ModuleOption func(*Module)

// NewModule creates a new OpenTelemetry module, configured from the
// environment and then by the options.
func NewModule(opts ...ModuleOption) *Module {
	m := &Module{opts: opts}
	m.configure()
	return m
}

// configure reads the environment and applies the options on top.
//
// It runs in NewModule and again when the provider is built, and the second
// run is the one that counts. A module is constructed as an argument to
// tjo.New, before New has loaded .env, so the first read sees only what the
// process was started with.
//
// The names and the parsing are the ones the framework's own configuration
// uses, since this module replaced the provider the framework used to build:
// booleans are whatever strconv.ParseBool accepts, and metrics are switched on
// by OTEL_ENABLE_METRICS. OTEL_METRICS_ENABLED, which this module alone used to
// read, is still honoured.
func (m *Module) configure() {
	sampleRatio := 1.0
	if ratio := os.Getenv("OTEL_SAMPLE_RATIO"); ratio != "" {
		if parsed, err := strconv.ParseFloat(ratio, 64); err == nil {
			sampleRatio = parsed
		}
	}

	m.config = Config{
		ServiceName:    os.Getenv("OTEL_SERVICE_NAME"),
		ServiceVersion: os.Getenv("OTEL_SERVICE_VERSION"),
		Environment:    os.Getenv("OTEL_ENVIRONMENT"),
		Endpoint:       os.Getenv("OTEL_ENDPOINT"),
		Exporter:       ExporterType(os.Getenv("OTEL_EXPORTER")),
		Insecure:       envBool("OTEL_INSECURE"),
		EnableTracing:  envBool("OTEL_ENABLED"),
		EnableMetrics:  envBool("OTEL_ENABLE_METRICS") || envBool("OTEL_METRICS_ENABLED"),
		SampleRatio:    sampleRatio,
	}

	switch os.Getenv("OTEL_SAMPLER") {
	case "never":
		m.config.Sampler = SamplerNever
	case "ratio":
		m.config.Sampler = SamplerRatio
	case "parent":
		m.config.Sampler = SamplerParentBased
	default:
		m.config.Sampler = SamplerAlways
	}

	for _, opt := range m.opts {
		opt(m)
	}
}

func envBool(key string) bool {
	b, _ := strconv.ParseBool(os.Getenv(key))
	return b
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

// WithZipkinExporter configures Zipkin export to the given endpoint
func WithZipkinExporter(endpoint string) ModuleOption {
	return func(m *Module) {
		m.config.Exporter = ExporterZipkin
		m.config.Endpoint = endpoint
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

// Initialize creates the OpenTelemetry provider, unless HTTPMiddleware already
// has. This is called automatically during app.New().
func (m *Module) Initialize(g interface{}) error {
	return m.start()
}

// HTTPMiddleware returns the middleware that traces every request, or nil when
// tracing is not configured.
//
// The framework calls it while building the router, which is before any module
// is initialised. Tracing has to be the outermost middleware, or a request the
// session or CSRF layer rejects is never traced, and a router takes no
// middleware once it has routes. So the provider is built here, on first use,
// and Initialize finds it already there.
func (m *Module) HTTPMiddleware() (func(http.Handler) http.Handler, error) {
	if err := m.start(); err != nil {
		return nil, err
	}
	if !m.IsEnabled() {
		return nil, nil
	}
	return m.Provider.Middleware(), nil
}

// start builds the provider once.
func (m *Module) start() error {
	if m.Provider != nil {
		return nil
	}

	m.configure()

	// Nothing to build without a service name, or with tracing switched off.
	// The second half matters where the module stays registered and the
	// environment decides: a machine with OTEL_SERVICE_NAME set and
	// OTEL_ENABLED unset has no collector, and validating the configuration
	// there fails on an endpoint that was never going to be contacted.
	if m.config.ServiceName == "" || !m.config.EnableTracing {
		return nil
	}

	provider, err := New(m.config)
	if err != nil {
		return err
	}

	m.Provider = provider
	return nil
}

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
