package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

// sdktraceStartAttributes wraps attributes as a span start option, mirroring
// how otelgin attaches request attributes when it starts the server span.
func sdktraceStartAttributes(attrs ...attribute.KeyValue) trace.SpanStartOption {
	return trace.WithAttributes(attrs...)
}

// exportSpanOverOTLP sends one span carrying attrs through the real OTLP/HTTP
// protobuf exporter to a fake collector and decodes what the collector
// received. Parameters: t is the calling test; processors run ahead of the
// exporting batcher, exactly as newTracerProvider registers the sanitizer; attrs
// are the span's start-time attributes. It requires ForceFlush to succeed and
// the collector to receive exactly one request holding exactly one span, and
// returns that span's exported attributes keyed by attribute name.
func exportSpanOverOTLP(t *testing.T, processors []sdktrace.SpanProcessor, attrs ...attribute.KeyValue) map[string]*commonpb.AnyValue {
	t.Helper()

	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read export request body", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)

	ctx := context.Background()
	exporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpoint(strings.TrimPrefix(collector.URL, "http://")),
		otlptracehttp.WithInsecure(),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}),
	)
	require.NoError(t, err)

	opts := make([]sdktrace.TracerProviderOption, 0, len(processors)+1)
	for _, processor := range processors {
		opts = append(opts, sdktrace.WithSpanProcessor(processor))
	}
	opts = append(opts, sdktrace.WithBatcher(exporter))
	provider := sdktrace.NewTracerProvider(opts...)
	t.Cleanup(func() { _ = provider.Shutdown(ctx) })

	_, span := provider.Tracer("test").Start(ctx, "req", sdktraceStartAttributes(attrs...))
	span.End()
	require.NoError(t, provider.ForceFlush(ctx), "the export request must be delivered")

	mu.Lock()
	captured := slices.Clone(bodies)
	mu.Unlock()
	require.Len(t, captured, 1, "collector must receive exactly one export request")

	var request coltracepb.ExportTraceServiceRequest
	require.NoError(t, proto.Unmarshal(captured[0], &request))
	require.Len(t, request.GetResourceSpans(), 1)
	scopeSpans := request.GetResourceSpans()[0].GetScopeSpans()
	require.Len(t, scopeSpans, 1)
	spans := scopeSpans[0].GetSpans()
	require.Len(t, spans, 1)
	require.Equal(t, "req", spans[0].GetName())

	exported := make(map[string]*commonpb.AnyValue, len(spans[0].GetAttributes()))
	for _, kv := range spans[0].GetAttributes() {
		exported[kv.GetKey()] = kv.GetValue()
	}
	return exported
}
