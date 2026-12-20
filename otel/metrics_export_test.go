package otel

import (
	"context"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/logging"
	otelapi "go.opentelemetry.io/otel"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// fakeCollector is an OTLP metrics endpoint on 127.0.0.1, in the test.
type fakeCollector struct {
	colmetrics.UnimplementedMetricsServiceServer

	mu       sync.Mutex
	requests []*colmetrics.ExportMetricsServiceRequest
	headers  []metadata.MD
}

func (c *fakeCollector) Export(ctx context.Context, req *colmetrics.ExportMetricsServiceRequest) (*colmetrics.ExportMetricsServiceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	c.headers = append(c.headers, md)
	return &colmetrics.ExportMetricsServiceResponse{}, nil
}

func (c *fakeCollector) exports() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

// last returns the metrics of the last export by name, and its headers.
func (c *fakeCollector) last(t *testing.T) (map[string]*metricspb.Metric, metadata.MD, map[string]string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.requests) == 0 {
		t.Fatal("the collector received nothing")
	}
	req := c.requests[len(c.requests)-1]
	out := map[string]*metricspb.Metric{}
	resource := map[string]string{}
	for _, rm := range req.ResourceMetrics {
		for _, a := range rm.GetResource().GetAttributes() {
			resource[a.Key] = a.GetValue().GetStringValue()
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				out[m.Name] = m
			}
		}
	}
	return out, c.headers[len(c.headers)-1], resource
}

func startCollector(t *testing.T) (*fakeCollector, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeCollector{}
	srv := grpc.NewServer()
	colmetrics.RegisterMetricsServiceServer(srv, c)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return c, lis.Addr().String()
}

// EnableMetrics exports the application's registry over OTLP: counters,
// gauges and histograms, with the trace exporter's endpoint, headers and
// resource (#325).
func TestMetricsAreExportedOverOTLP(t *testing.T) {
	collector, addr := startCollector(t)

	reg := logging.NewMetricRegistry()
	requests := logging.NewCounter("http_requests_total", map[string]string{"route": "/x"})
	active := logging.NewGauge("http_active_connections", nil)
	duration := logging.NewHistogram("http_request_duration_seconds", nil)
	reg.Register(requests)
	reg.Register(active)
	reg.Register(duration)
	requests.Add(3)
	active.Set(5)
	for _, v := range []float64{0.003, 0.2, 7, 20} {
		duration.Observe(v)
	}

	p, err := New(Config{
		ServiceName:    "metrics-test",
		Endpoint:       addr,
		Insecure:       true,
		Headers:        map[string]string{"x-api-key": "k"},
		EnableMetrics:  true,
		DisableTracing: true,
		MetricRegistry: reg,
		MetricInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !p.MetricsEnabled() || p.MeterProvider() == nil {
		t.Fatal("metrics are not enabled")
	}
	if p.IsEnabled() {
		t.Error("tracing is on, with DisableTracing")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.ForceFlush(ctx); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}

	metrics, md, resource := collector.last(t)
	if got := md.Get("x-api-key"); len(got) != 1 || got[0] != "k" {
		t.Errorf("headers: %v", md)
	}
	if resource["service.name"] != "metrics-test" {
		t.Errorf("resource: %v", resource)
	}

	sum := metrics["http_requests_total"].GetSum()
	if sum == nil || !sum.IsMonotonic || sum.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE ||
		len(sum.DataPoints) != 1 || sum.DataPoints[0].GetAsInt() != 3 {
		t.Errorf("counter: %v", metrics["http_requests_total"])
	} else if a := sum.DataPoints[0].Attributes; len(a) != 1 || a[0].Key != "route" || a[0].GetValue().GetStringValue() != "/x" {
		t.Errorf("counter labels: %v", a)
	}

	gauge := metrics["http_active_connections"].GetGauge()
	if gauge == nil || len(gauge.DataPoints) != 1 || gauge.DataPoints[0].GetAsInt() != 5 {
		t.Errorf("gauge: %v", metrics["http_active_connections"])
	}

	hist := metrics["http_request_duration_seconds"].GetHistogram()
	if hist == nil || len(hist.DataPoints) != 1 {
		t.Fatalf("histogram: %v", metrics["http_request_duration_seconds"])
	}
	dp := hist.DataPoints[0]
	wantBounds := []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	wantCounts := []uint64{1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 1}
	if dp.Count != 4 || math.Abs(dp.GetSum()-27.203) > 1e-9 || !equalF(dp.ExplicitBounds, wantBounds) || !equalU(dp.BucketCounts, wantCounts) {
		t.Errorf("histogram: count %d sum %v bounds %v counts %v", dp.Count, dp.GetSum(), dp.ExplicitBounds, dp.BucketCounts)
	}

	// Shutdown exports what was counted since, and a second Shutdown is a
	// no-op.
	requests.Inc()
	before := collector.exports()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if collector.exports() <= before {
		t.Fatal("Shutdown exported nothing")
	}
	if m, _, _ := collector.last(t); m["http_requests_total"].GetSum().DataPoints[0].GetAsInt() != 4 {
		t.Errorf("the last export has %v", m["http_requests_total"])
	}
	if err := p.Shutdown(ctx); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}
}

func equalF(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalU(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A histogram read while it is observed can be torn: count and buckets are
// not read together. The point is made consistent rather than exported
// with buckets that sum to more, or less, than its count.
func TestATornHistogramReadIsMadeConsistent(t *testing.T) {
	for name, c := range map[string]struct {
		cumulative []int64
		count      int64
		want       []uint64
		wantCount  uint64
	}{
		"consistent":              {[]int64{1, 2, 2}, 3, []uint64{1, 1, 0, 1}, 3},
		"a bucket read too early": {[]int64{2, 1, 3}, 3, []uint64{2, 0, 1, 0}, 3},
		"count read too early":    {[]int64{1, 2, 4}, 3, []uint64{1, 1, 2, 0}, 4},
		"empty":                   {[]int64{0, 0, 0}, 0, []uint64{0, 0, 0, 0}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			counts, count := bucketCounts(c.cumulative, c.count)
			var total uint64
			for _, n := range counts {
				total += n
			}
			if !equalU(counts, c.want) || count != c.wantCount || total != count {
				t.Errorf("bucketCounts(%v, %d) = %v, %d (buckets sum to %d)", c.cumulative, c.count, counts, count, total)
			}
		})
	}
}

// Validate no longer turns tracing off when metrics are on (#325):
// DisableTracing says metrics only.
func TestValidateKeepsTracingWithMetrics(t *testing.T) {
	for name, c := range map[string]struct {
		cfg         Config
		wantTracing bool
		wantErr     bool
	}{
		"nothing set":         {Config{}, true, false},
		"metrics":             {Config{EnableMetrics: true}, true, false},
		"metrics only":        {Config{EnableMetrics: true, DisableTracing: true}, false, false},
		"tracing and metrics": {Config{EnableMetrics: true, EnableTracing: true}, true, false},
		"nothing to export":   {Config{DisableTracing: true}, false, true},
		"both tracing flags":  {Config{EnableTracing: true, DisableTracing: true, EnableMetrics: true}, false, true},
		"a negative interval": {Config{EnableMetrics: true, MetricInterval: -time.Second}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := c.cfg
			cfg.ServiceName, cfg.Exporter = "svc", ExporterNone
			err := cfg.Validate()
			if (err != nil) != c.wantErr {
				t.Fatalf("Validate() = %v, want error %v", err, c.wantErr)
			}
			if err == nil && cfg.EnableTracing != c.wantTracing {
				t.Errorf("EnableTracing = %v, want %v", cfg.EnableTracing, c.wantTracing)
			}
		})
	}
}

// With EnableMetrics and nothing else, the provider traces and has a
// meter provider: before #325 it had neither.
func TestEnableMetricsAloneTracesAndMeters(t *testing.T) {
	p, err := New(Config{ServiceName: "svc", Exporter: ExporterNone, EnableMetrics: true})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Shutdown(context.Background())
	if !p.IsEnabled() || p.Tracer() == nil {
		t.Error("EnableMetrics alone left tracing off")
	}
	if !p.MetricsEnabled() || p.MeterProvider() == nil {
		t.Error("EnableMetrics built no meter provider")
	}
	if otelapi.GetMeterProvider() != p.MeterProvider() {
		t.Error("the meter provider is not registered globally, so the OTel metrics API does not reach it")
	}
}
