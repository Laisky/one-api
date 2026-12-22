package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
)

// TestSanitizeAttributesRewritesOnlyInvalidStrings pins the processor's
// contract: valid strings, non-string values and empty input produce no
// replacements; invalid UTF-8 strings and string slices are rewritten with
// U+FFFD in place of every invalid byte run.
func TestSanitizeAttributesRewritesOnlyInvalidStrings(t *testing.T) {
	t.Parallel()

	require.Nil(t, sanitizeAttributes(nil))
	require.Nil(t, sanitizeAttributes([]attribute.KeyValue{
		attribute.String("url.path", "/v1/chat/completions"),
		attribute.String("unicode", "/模型/é"),
		attribute.Int("http.response.status_code", 200),
		attribute.Bool("ok", true),
		attribute.StringSlice("list", []string{"a", "b"}),
	}))

	fixed := sanitizeAttributes([]attribute.KeyValue{
		attribute.String("url.path", "/\xc0"),
		attribute.String("fine", "/fine"),
		attribute.StringSlice("mixed", []string{"ok", "bad\xff\xfe", "ok2"}),
	})
	require.Len(t, fixed, 2)
	require.Equal(t, attribute.String("url.path", "/�"), fixed[0])
	require.Equal(t, attribute.StringSlice("mixed", []string{"ok", "bad�", "ok2"}), fixed[1])
}

// TestUTF8AttributeSanitizerRewritesSpanAttributes verifies the processor
// rewrites start-time attributes on a real SDK span (the mechanism otelgin
// relies on) while leaving valid attributes and later attributes untouched.
func TestUTF8AttributeSanitizerRewritesSpanAttributes(t *testing.T) {
	t.Parallel()

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(newUTF8AttributeSanitizer()),
		sdktrace.WithSyncer(exporter),
	)
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	_, span := provider.Tracer("test").Start(context.Background(), "req",
		sdktraceStartAttributes(
			attribute.String("url.path", "/\xc0"),
			attribute.String("http.request.method", "GET"),
		))
	span.SetAttributes(attribute.Int("http.response.status_code", 200))
	span.End()

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	got := map[attribute.Key]attribute.Value{}
	for _, kv := range spans[0].Attributes {
		got[kv.Key] = kv.Value
	}
	require.Equal(t, "/�", got["url.path"].AsString())
	require.Equal(t, "GET", got["http.request.method"].AsString())
	require.Equal(t, int64(200), got["http.response.status_code"].AsInt64())
	for _, kv := range spans[0].Attributes {
		if kv.Value.Type() == attribute.STRING {
			require.True(t, utf8.ValidString(kv.Value.AsString()), "attribute %s", kv.Key)
		}
	}
}

// TestNewTracerProviderExportsNonUTF8RequestPath is the end-to-end regression
// for the production incident on the tracing side: GET /%c0 through the real
// otelgin middleware produces a server span whose url.path attribute is the
// raw byte 0xC0. Before otlptrace v1.48.0 such a span made the OTLP HTTP
// exporter fail to marshal the batch ("string field contains invalid UTF-8")
// and drop every span in it; the production pipeline must deliver the batch.
func TestNewTracerProviderExportsNonUTF8RequestPath(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	var received atomic.Int64
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		received.Add(1)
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

	provider := newTracerProvider(exporter, nil)
	t.Cleanup(func() { _ = provider.Shutdown(ctx) })

	router := gin.New()
	router.Use(otelgin.Middleware("one-api-test", otelgin.WithTracerProvider(provider)))
	router.NoRoute(func(c *gin.Context) { c.Status(http.StatusOK) })

	for _, rawPath := range []string{"/healthy", "/%c0", "/backup/%ff/.env"} {
		req := httptest.NewRequest(http.MethodGet, rawPath, nil)
		req.Header.Set("User-Agent", "scanner/1.0 \xc0\xc1")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	}

	require.NoError(t, provider.ForceFlush(ctx), "a batch containing the /%%c0 span must still export")
	require.Equal(t, int64(1), received.Load(), "collector must receive the batch instead of it being dropped")
}

// TestTracerProviderWithoutSanitizerExportsInvalidUTF8AsBytes pins the OTLP
// exporter behaviour the sanitizer is layered on. Up to otlptrace v1.47.0 one
// invalid UTF-8 string attribute made proto.Marshal reject the whole export
// request, dropping the batch. Since v1.48.0 (GHSA-49pp-h3pg-v763) the
// exporter delivers the batch but encodes such a value as an AnyValue
// bytes_value holding the raw bytes, so url.path stops being a string
// attribute. With the sanitizer the same span exports url.path as a valid
// UTF-8 string_value. A dependency change that brings back batch drops or
// alters either mapping fails here.
func TestTracerProviderWithoutSanitizerExportsInvalidUTF8AsBytes(t *testing.T) {
	t.Parallel()

	attrs := []attribute.KeyValue{
		attribute.String("url.path", "/\xc0"),
		attribute.String("http.request.method", "GET"),
	}

	raw := exportSpanOverOTLP(t, nil, attrs...)
	require.NotNil(t, raw["url.path"])
	require.IsType(t, &commonpb.AnyValue_BytesValue{}, raw["url.path"].GetValue(),
		"without the sanitizer the exporter must map invalid UTF-8 to bytes_value")
	require.Equal(t, []byte("/\xc0"), raw["url.path"].GetBytesValue())
	require.Equal(t, "GET", raw["http.request.method"].GetStringValue())

	sanitized := exportSpanOverOTLP(t, []sdktrace.SpanProcessor{newUTF8AttributeSanitizer()}, attrs...)
	require.NotNil(t, sanitized["url.path"])
	require.IsType(t, &commonpb.AnyValue_StringValue{}, sanitized["url.path"].GetValue(),
		"with the sanitizer url.path must stay a string attribute")
	require.Equal(t, "/\uFFFD", sanitized["url.path"].GetStringValue())
	require.Equal(t, "GET", sanitized["http.request.method"].GetStringValue())
}

// TestNewTracerProviderRegistersUTF8Sanitizer guards the wiring that the
// export tests cannot observe: privacySpanExporter strips url.path before the
// OTLP exporter sees it, and the exporter tolerates invalid UTF-8 since
// v1.48.0. A span processor registered next to the batcher therefore checks
// directly that newTracerProvider still sanitizes start-time attributes for
// every span consumer.
func TestNewTracerProviderRegistersUTF8Sanitizer(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	provider := newTracerProvider(tracetest.NewNoopExporter(), nil)
	t.Cleanup(func() { _ = provider.Shutdown(ctx) })
	recorder := tracetest.NewSpanRecorder()
	provider.RegisterSpanProcessor(recorder)

	_, span := provider.Tracer("test").Start(ctx, "req", sdktraceStartAttributes(
		attribute.String("url.path", "/\xc0"),
		attribute.StringSlice("http.request.header.accept", []string{"ok", "bad\xff"}),
	))
	span.End()

	ended := recorder.Ended()
	require.Len(t, ended, 1)
	got := map[attribute.Key]attribute.Value{}
	for _, kv := range ended[0].Attributes() {
		got[kv.Key] = kv.Value
	}
	require.Equal(t, "/\uFFFD", got["url.path"].AsString())
	require.Equal(t, []string{"ok", "bad\uFFFD"}, got["http.request.header.accept"].AsStringSlice())
}
