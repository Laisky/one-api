package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestPrivateOTLPWholeExportDeadline(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(peer.Close)
	res := sdkresource.Empty()
	now := time.Now()
	span := tracetest.SpanStub{Name: "timeout-test", Resource: res, StartTime: now.Add(-time.Second), EndTime: now}.Snapshot()
	var record sdklog.Record
	record.SetTimestamp(now)
	record.SetBody(attribute.StringValue("deadline-test"))
	gauge := &metricdata.ResourceMetrics{Resource: res, ScopeMetrics: []metricdata.ScopeMetrics{{Metrics: []metricdata.Metrics{{Name: "deadline_test", Data: metricdata.Gauge[int64]{DataPoints: []metricdata.DataPoint[int64]{{Time: now, Value: 1}}}}}}}}
	client := peer.Client()
	client.Timeout = 10 * time.Second
	type signal struct {
		name string
		run  func(context.Context, bool) error
	}
	signals := []signal{
		{"trace", func(ctx context.Context, custom bool) error {
			opts := []otlptracehttp.Option{otlptracehttp.WithEndpointURL(peer.URL)}
			if custom {
				opts = append(opts, otlptracehttp.WithHTTPClient(client))
			}
			e, err := otlptracehttp.New(ctx, opts...)
			if err != nil {
				return err
			}
			defer e.Shutdown(context.Background())
			var exporter sdktrace.SpanExporter = e
			if custom {
				exporter = privateTraceExporter{exporter}
			}
			return exporter.ExportSpans(ctx, []sdktrace.ReadOnlySpan{span})
		}},
		{"metric", func(ctx context.Context, custom bool) error {
			opts := []otlpmetrichttp.Option{otlpmetrichttp.WithEndpointURL(peer.URL)}
			if custom {
				opts = append(opts, otlpmetrichttp.WithHTTPClient(client))
			}
			e, err := otlpmetrichttp.New(ctx, opts...)
			if err != nil {
				return err
			}
			defer e.Shutdown(context.Background())
			var exporter sdkmetric.Exporter = e
			if custom {
				exporter = privateMetricExporter{exporter}
			}
			return exporter.Export(ctx, gauge)
		}},
		{"log", func(ctx context.Context, custom bool) error {
			opts := []otlploghttp.Option{otlploghttp.WithEndpointURL(peer.URL)}
			if custom {
				opts = append(opts, otlploghttp.WithHTTPClient(client))
			}
			e, err := otlploghttp.New(ctx, opts...)
			if err != nil {
				return err
			}
			defer e.Shutdown(context.Background())
			var exporter sdklog.Exporter = e
			if custom {
				exporter = privateLogExporter{exporter}
			}
			return exporter.Export(ctx, []sdklog.Record{record})
		}},
	}
	// Each real exporter is asked to retry beyond its prior 10s whole-export
	// bound. A per-request HTTP timeout alone cannot stop the retry wait.
	for _, s := range signals {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			for _, custom := range []bool{false, true} {
				ctx, cancel := context.WithTimeout(context.Background(), 13*time.Second)
				start := time.Now()
				err := s.run(ctx, custom)
				elapsed := time.Since(start)
				cancel()
				require.Error(t, err)
				require.Less(t, elapsed, 12*time.Second, "whole-export timeout (custom=%v)", custom)
			}
		})
	}
}
