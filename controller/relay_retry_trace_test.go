package controller

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/middleware"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/adaptor/xai"
	"github.com/Laisky/one-api/relay/channeltype"
	rcontroller "github.com/Laisky/one-api/relay/controller"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

type traceRetryFailedBody struct{}

func (traceRetryFailedBody) Read([]byte) (int, error) {
	return 0, errors.WithStack(io.ErrUnexpectedEOF)
}

func (traceRetryFailedBody) Close() error { return nil }

// TestRelayRetryTraceStartsAtFirstPayload drives the real retry controller and
// writer with a native streaming failure followed by a compatible response.
func TestRelayRetryTraceStartsAtFirstPayload(t *testing.T) {
	for _, mode := range []string{config.TraceWriteModeSync, config.TraceWriteModeBatched} {
		t.Run(mode, func(t *testing.T) {
			for _, flushed := range []bool{false, true} {
				name := "staged-status-retries"
				if flushed {
					name = "flushed-headers-block-retry"
				}
				t.Run(name, func(t *testing.T) {
					runTraceRetry(t, mode, flushed)
				})
			}
		})
	}
}

func runTraceRetry(t *testing.T, mode string, flushed bool) {
	t.Helper()

	initial := retryOrderChannel(1, "native", 10)
	initial.Type = channeltype.XAI
	fallback := retryOrderChannel(2, "compatible", 1)
	fallback.Type = channeltype.Groq
	setupRetryOrderDB(t, []*dbmodel.Channel{initial, fallback})
	require.NoError(t, dbmodel.DB.AutoMigrate(&dbmodel.Trace{}))
	previousMode, previousSinks, previousSample, previousRetries := config.TraceWriteMode, config.TraceSinks, config.TraceSampleRate, config.RetryTimes
	config.TraceWriteMode, config.TraceSinks, config.TraceSampleRate, config.RetryTimes = mode, []string{config.TraceSinkDB}, 1, 1
	require.NoError(t, tracing.InitSinks(context.Background()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, tracing.Shutdown(ctx))
		config.TraceWriteMode, config.TraceSinks, config.TraceSampleRate, config.RetryTimes = previousMode, previousSinks, previousSample, previousRetries
	})

	exporter := tracetest.NewInMemoryExporter()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { require.NoError(t, tracer.Shutdown(context.Background())) })
	const stream = "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\ndata: [DONE]\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(upstream.Close)
	previousClient := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = previousClient })

	previousRelay, previousError := relayHelperForTest, processChannelRelayErrorForTest
	processChannelRelayErrorForTest = func(context.Context, processChannelRelayErrorParams) {}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, graceful.Drain(ctx))
		relayHelperForTest, processChannelRelayErrorForTest = previousRelay, previousError
	})
	var attempts []int
	relayHelperForTest = func(c *gin.Context, _ int) *rmodel.ErrorWithStatusCode {
		channel := c.GetInt(ctxkey.ChannelId)
		attempts = append(attempts, channel)
		if channel == initial.Id {
			tracing.RecordTraceTimestamp(c, dbmodel.TimestampRequestForwarded)
			tracing.RecordTraceTimestamp(c, dbmodel.TimestampFirstUpstreamResponse)
			if flushed {
				c.Writer.Flush()
			}
			usage, failure := (&xai.Adaptor{}).DoResponse(c, &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: traceRetryFailedBody{},
			}, &meta.Meta{Mode: relaymode.ResponseAPI, IsStream: true})
			require.Nil(t, usage)
			require.NotNil(t, failure)
			require.ErrorIs(t, failure.RawError, io.ErrUnexpectedEOF)
			require.Equal(t, flushed, c.Writer.Written())
			require.Equal(t, !flushed, rcontroller.BillingAllowsRetry(c))
			return failure
		}

		// Put the two attempts in distinct millisecond bins; assert ordering, not timing.
		time.Sleep(10 * time.Millisecond)
		tracing.RecordTraceTimestamp(c, dbmodel.TimestampRequestForwarded)
		req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, upstream.URL, nil)
		require.NoError(t, err)
		resp, err := adaptor.DoRequest(c, req)
		require.NoError(t, err)
		failure, usage := openai_compatible.StreamHandler(c, resp, 3, retryOrderModel)
		require.Nil(t, failure)
		require.NotNil(t, usage)
		require.Equal(t, 4, usage.TotalTokens)
		return nil
	}

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		ctx, span := tracer.Tracer("retry-trace-test").Start(c.Request.Context(), "relay request")
		defer span.End()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}, middleware.TracingMiddleware())
	engine.POST("/v1/responses", func(c *gin.Context) {
		c.Set(ctxkey.Id, 1)
		c.Set(ctxkey.TokenId, 2)
		c.Set(ctxkey.Group, retryOrderGroup)
		c.Set(ctxkey.RequestModel, retryOrderModel)
		middleware.SetupContextForSelectedChannel(c, initial, retryOrderModel)
		Relay(c)
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{\"model\":\""+retryOrderModel+"\",\"input\":\"hi\",\"stream\":true}"))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	if flushed {
		require.NoError(t, tracing.Flush(t.Context()))
		require.Equal(t, []int{initial.Id}, attempts)
		return
	}
	require.Equal(t, []int{initial.Id, fallback.Id}, attempts)
	require.Contains(t, rec.Body.String(), "reply")

	require.NoError(t, tracing.Flush(t.Context()))
	var row dbmodel.Trace
	require.NoError(t, dbmodel.DB.First(&row).Error)
	marks, err := row.GetTraceTimestamps()
	require.NoError(t, err)
	require.NotNil(t, marks.FirstUpstreamResponse)
	require.NotNil(t, marks.FirstClientResponse)
	require.NotNil(t, marks.UpstreamCompleted)
	require.Equal(t, marks.FirstClientResponse, row.TsFirstClientResponse)
	require.Equal(t, marks.UpstreamCompleted, row.TsUpstreamCompleted)
	require.GreaterOrEqual(t, *marks.FirstClientResponse, *marks.FirstUpstreamResponse, "first payload must belong to the successful attempt")
	require.GreaterOrEqual(t, *marks.UpstreamCompleted, *marks.FirstClientResponse)
	durations := calculateTraceDurations(marks)
	require.LessOrEqual(t, durations["streaming_time"].(int64), durations["upstream_body_time"].(int64))

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	var firstPayload, lastHeaders, completion time.Time
	count := 0
	for _, event := range spans[0].Events {
		switch event.Name {
		case dbmodel.TimestampFirstUpstreamResponse:
			lastHeaders = event.Time
		case dbmodel.TimestampFirstClientResponse:
			firstPayload = event.Time
			count++
		case dbmodel.TimestampUpstreamCompleted:
			completion = event.Time
		}
	}
	require.Equal(t, 1, count)
	require.False(t, lastHeaders.IsZero())
	require.False(t, completion.IsZero())
	require.False(t, firstPayload.Before(lastHeaders))
	require.False(t, completion.Before(firstPayload))
}
