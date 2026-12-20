package otel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// Provider manages OpenTelemetry tracing and metrics.
type Provider struct {
	config         Config
	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
	tracer         trace.Tracer
	propagator     propagation.TextMapPropagator
	shutdownOnce   sync.Once
	shutdown       bool
	mu             sync.RWMutex
}

// New creates a new OpenTelemetry provider with the given configuration.
func New(cfg Config) (*Provider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	p := &Provider{
		config: cfg,
	}

	// Both providers are built before either is registered globally, so a
	// metrics failure leaves no tracer provider behind, registered or
	// running.
	ctx := context.Background()
	res, err := p.createResource(ctx)
	if err != nil {
		return nil, err
	}
	if cfg.EnableTracing {
		if err := p.initTracing(ctx, res); err != nil {
			return nil, fmt.Errorf("otel: failed to initialize tracing: %w", err)
		}
	}
	if cfg.EnableMetrics {
		mp, err := p.newMeterProvider(ctx, res)
		if err != nil {
			if p.tracerProvider != nil {
				_ = p.tracerProvider.Shutdown(ctx)
			}
			return nil, fmt.Errorf("otel: failed to initialize metrics: %w", err)
		}
		p.meterProvider = mp
	}

	if p.tracerProvider != nil {
		otel.SetTracerProvider(p.tracerProvider)
		p.setupPropagation()
	}
	if p.meterProvider != nil {
		otel.SetMeterProvider(p.meterProvider)
	}
	return p, nil
}

// initTracing builds the tracer provider. New registers it.
func (p *Provider) initTracing(ctx context.Context, res *resource.Resource) error {
	// Create exporter
	exporter, err := p.createExporter(ctx)
	if err != nil {
		return err
	}

	// Create sampler
	sampler := p.createSampler()

	// Create tracer provider
	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sampler),
	}

	if exporter != nil {
		opts = append(opts, sdktrace.WithBatcher(exporter))
	}

	p.tracerProvider = sdktrace.NewTracerProvider(opts...)

	// Create tracer for this service
	p.tracer = p.tracerProvider.Tracer(
		p.config.ServiceName,
		trace.WithInstrumentationVersion(p.config.ServiceVersion),
	)

	return nil
}

// createExporter creates the appropriate span exporter.
func (p *Provider) createExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	switch p.config.Exporter {
	case ExporterOTLP:
		return p.createOTLPExporter(ctx)
	case ExporterJaeger:
		// Jaeger now recommends using OTLP
		// The native Jaeger exporter is deprecated
		return p.createOTLPExporter(ctx)
	case ExporterNone:
		return nil, nil
	default:
		return nil, fmt.Errorf("unknown exporter: %s", p.config.Exporter)
	}
}

// createOTLPExporter creates an OTLP gRPC exporter.
func (p *Provider) createOTLPExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	opts := []otlptracegrpc.Option{
		otlptracegrpc.WithEndpoint(p.config.Endpoint),
	}

	if p.config.Insecure {
		opts = append(opts, otlptracegrpc.WithInsecure())
	}

	if len(p.config.Headers) > 0 {
		opts = append(opts, otlptracegrpc.WithHeaders(p.config.Headers))
	}

	client := otlptracegrpc.NewClient(opts...)
	return otlptrace.New(ctx, client)
}

// createResource creates the resource describing this service.
func (p *Provider) createResource(ctx context.Context) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(p.config.ServiceName),
	}

	if p.config.ServiceVersion != "" {
		attrs = append(attrs, semconv.ServiceVersion(p.config.ServiceVersion))
	}

	if p.config.Environment != "" {
		attrs = append(attrs, semconv.DeploymentEnvironmentNameKey.String(p.config.Environment))
	}

	// Add custom resource attributes
	for k, v := range p.config.ResourceAttributes {
		attrs = append(attrs, attribute.String(k, v))
	}

	return resource.NewWithAttributes(
		semconv.SchemaURL,
		attrs...,
	), nil
}

// createSampler creates the appropriate sampler.
func (p *Provider) createSampler() sdktrace.Sampler {
	switch p.config.Sampler {
	case SamplerAlways:
		return sdktrace.AlwaysSample()
	case SamplerNever:
		return sdktrace.NeverSample()
	case SamplerRatio:
		return sdktrace.TraceIDRatioBased(p.config.SampleRatio)
	case SamplerParentBased:
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	default:
		return sdktrace.AlwaysSample()
	}
}

// setupPropagation configures context propagation.
func (p *Provider) setupPropagation() {
	var propagators []propagation.TextMapPropagator

	// Always include W3C TraceContext
	propagators = append(propagators, propagation.TraceContext{})

	// Optionally include Baggage
	propagators = append(propagators, propagation.Baggage{})

	p.propagator = propagation.NewCompositeTextMapPropagator(propagators...)
	otel.SetTextMapPropagator(p.propagator)
}

// Tracer returns the tracer for creating spans.
func (p *Provider) Tracer() trace.Tracer {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.tracer
}

// TracerProvider returns the underlying tracer provider.
func (p *Provider) TracerProvider() *sdktrace.TracerProvider {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.tracerProvider
}

// Propagator returns the text map propagator for context injection/extraction.
func (p *Provider) Propagator() propagation.TextMapPropagator {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.propagator
}

// MeterProvider returns the meter provider, or nil without EnableMetrics.
func (p *Provider) MeterProvider() *sdkmetric.MeterProvider {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.meterProvider
}

// MetricsEnabled reports whether metrics are exported and the provider is
// not shut down.
func (p *Provider) MetricsEnabled() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.meterProvider != nil && !p.shutdown
}

// Config returns the provider configuration.
func (p *Provider) Config() Config {
	return p.config
}

// IsEnabled returns true if tracing is enabled and the provider is active.
func (p *Provider) IsEnabled() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.config.EnableTracing && !p.shutdown && p.tracer != nil
}

// Shutdown flushes and stops the tracer and meter providers, within at most
// 5 seconds. The meter provider exports once more as it stops, so what was
// counted since the last interval is not lost. Calls after the first return
// nil.
func (p *Provider) Shutdown(ctx context.Context) error {
	var err error
	p.shutdownOnce.Do(func() {
		p.mu.Lock()
		p.shutdown = true
		tp, mp := p.tracerProvider, p.meterProvider
		p.mu.Unlock()

		shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var errs []error
		if tp != nil {
			errs = append(errs, tp.Shutdown(shutdownCtx))
		}
		if mp != nil {
			errs = append(errs, mp.Shutdown(shutdownCtx))
		}
		err = errors.Join(errs...)
	})
	return err
}

// ForceFlush exports all pending spans and metrics now. The lock is not held
// while it does, so a slow collector does not block Tracer and the rest.
func (p *Provider) ForceFlush(ctx context.Context) error {
	p.mu.RLock()
	tp, mp := p.tracerProvider, p.meterProvider
	p.mu.RUnlock()

	var errs []error
	if tp != nil {
		errs = append(errs, tp.ForceFlush(ctx))
	}
	if mp != nil {
		errs = append(errs, mp.ForceFlush(ctx))
	}
	return errors.Join(errs...)
}
