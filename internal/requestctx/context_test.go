package requestctx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	gutils "github.com/Laisky/go-utils/v7"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
)

// TestRequestContextParity verifies that the ordinary request retains its
// logger, client cancellation and legacy wire ID, but background work only
// carries observability values.
func TestRequestContextParity(t *testing.T) {
	type requestValue struct{}
	router := gin.New()
	requestLogger := glog.Shared.Named("request-test")
	const legacyTraceID = "1234:5678:0:1"
	span := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled,
	})
	ctx, cancel := context.WithCancel(context.WithValue(trace.ContextWithSpanContext(t.Context(), span), requestValue{}, "request-only"))
	defer cancel()
	var live, detached context.Context
	router.Use(NewLoggerMiddleware(WithLogger(requestLogger), WithLevel(glog.LevelDebug.String())))
	router.POST("/test", func(c *gin.Context) {
		bound := requestLogger.Named("bound")
		SetLogger(c, bound)
		live = Ctx(c)
		detached = BackgroundCtx(c)
		require.Same(t, bound, GetLogger(c.Request.Context()))
		require.Same(t, bound, GetLogger(detached))
		resolved, ok := GetGinCtxFromStdCtx(live)
		require.True(t, ok)
		require.Same(t, c, resolved)
		require.Equal(t, "request-only", live.Value(requestValue{}))
		_, ok = GetGinCtxFromStdCtx(detached)
		require.False(t, ok)
		require.Nil(t, detached.Value(requestValue{}))
		require.Equal(t, span, trace.SpanContextFromContext(detached))
		require.Equal(t, legacyTraceID, detached.Value(gutils.TracingKey))
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/test", nil).WithContext(ctx)
	req.Header.Set(gutils.TracingKey.String(), legacyTraceID)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, legacyTraceID, rec.Header().Get(gutils.TracingKey.String()))
	require.Empty(t, rec.Header().Get("X-Request-ID"), "the downstream application owns its request ID header")
	cancel()
	require.ErrorIs(t, live.Err(), context.Canceled)
	require.NoError(t, detached.Err())
}
