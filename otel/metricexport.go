package otel

import (
	"context"
	"sort"
	"time"

	"github.com/jimmitjoo/tjo/logging"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
)

// registryScope names the metrics that come from a logging.MetricRegistry.
var registryScope = instrumentation.Scope{Name: "github.com/jimmitjoo/tjo/logging"}

// registryProducer hands a logging.MetricRegistry to the OTel SDK on each
// collection (#325). The registry's metrics are already aggregated, which is
// what a Producer is for: the SDK has no observable histogram.
type registryProducer struct {
	registry *logging.MetricRegistry
	start    time.Time
	now      func() time.Time
}

// Produce reads every metric in the registry. Counters are cumulative
// monotonic sums, gauges gauges, and histograms cumulative histograms;
// a metric of any other type is not exported.
func (p *registryProducer) Produce(context.Context) ([]metricdata.ScopeMetrics, error) {
	all := p.registry.GetAll()
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)

	now := p.now()
	out := make([]metricdata.Metrics, 0, len(names))
	for _, name := range names {
		m := all[name]
		attrs := labelSet(m.Labels())
		switch v := m.(type) {
		case *logging.Counter:
			out = append(out, metricdata.Metrics{Name: name, Data: metricdata.Sum[int64]{
				Temporality: metricdata.CumulativeTemporality,
				IsMonotonic: true,
				DataPoints:  []metricdata.DataPoint[int64]{{Attributes: attrs, StartTime: p.start, Time: now, Value: v.Get()}},
			}})
		case *logging.Gauge:
			out = append(out, metricdata.Metrics{Name: name, Data: metricdata.Gauge[int64]{
				DataPoints: []metricdata.DataPoint[int64]{{Attributes: attrs, Time: now, Value: v.Get()}},
			}})
		case *logging.Histogram:
			bounds, cumulative, count, sum := v.Snapshot()
			counts, total := bucketCounts(cumulative, count)
			out = append(out, metricdata.Metrics{Name: name, Data: metricdata.Histogram[float64]{
				Temporality: metricdata.CumulativeTemporality,
				DataPoints: []metricdata.HistogramDataPoint[float64]{{
					Attributes:   attrs,
					StartTime:    p.start,
					Time:         now,
					Count:        total,
					Bounds:       bounds,
					BucketCounts: counts,
					Sum:          sum,
				}},
			}})
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return []metricdata.ScopeMetrics{{Scope: registryScope, Metrics: out}}, nil
}

// bucketCounts turns a histogram's cumulative counts into OTLP's per-bucket
// counts, with the overflow bucket last, and returns them with the count they
// sum to. The counts were read one at a time while observations went on, so
// each is raised to at least the one before it, and the count to at least
// the last: never a negative bucket, and never buckets that disagree with the
// count.
func bucketCounts(cumulative []int64, count int64) ([]uint64, uint64) {
	counts := make([]uint64, len(cumulative)+1)
	var floor int64
	for i, c := range cumulative {
		if c < floor {
			c = floor
		}
		counts[i] = uint64(c - floor)
		floor = c
	}
	if count < floor {
		count = floor
	}
	counts[len(cumulative)] = uint64(count - floor)
	return counts, uint64(count)
}

// labelSet is a metric's labels as attributes.
func labelSet(labels map[string]string) attribute.Set {
	kv := make([]attribute.KeyValue, 0, len(labels))
	for k, v := range labels {
		kv = append(kv, attribute.String(k, v))
	}
	return attribute.NewSet(kv...)
}

// newMeterProvider builds the meter provider for EnableMetrics: an OTLP
// exporter on the trace exporter's endpoint, read every MetricInterval, with
// the registry bridged in. ExporterNone gives a provider that exports nothing,
// as it does for tracing.
func (p *Provider) newMeterProvider(ctx context.Context, res *resource.Resource) (*sdkmetric.MeterProvider, error) {
	opts := []sdkmetric.Option{sdkmetric.WithResource(res)}
	if p.config.Exporter == ExporterNone {
		return sdkmetric.NewMeterProvider(opts...), nil
	}

	exporterOpts := []otlpmetricgrpc.Option{otlpmetricgrpc.WithEndpoint(p.config.Endpoint)}
	if p.config.Insecure {
		exporterOpts = append(exporterOpts, otlpmetricgrpc.WithInsecure())
	}
	if len(p.config.Headers) > 0 {
		exporterOpts = append(exporterOpts, otlpmetricgrpc.WithHeaders(p.config.Headers))
	}
	exporter, err := otlpmetricgrpc.New(ctx, exporterOpts...)
	if err != nil {
		return nil, err
	}

	readerOpts := []sdkmetric.PeriodicReaderOption{}
	if p.config.MetricInterval > 0 {
		readerOpts = append(readerOpts, sdkmetric.WithInterval(p.config.MetricInterval))
	}
	if p.config.MetricRegistry != nil {
		readerOpts = append(readerOpts, sdkmetric.WithProducer(&registryProducer{
			registry: p.config.MetricRegistry,
			start:    time.Now(),
			now:      time.Now,
		}))
	}
	opts = append(opts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter, readerOpts...)))
	return sdkmetric.NewMeterProvider(opts...), nil
}
