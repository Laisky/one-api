package requestctx

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	gutils "github.com/Laisky/go-utils/v7"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestAccessLogParity checks the Zap access event and response header through a live Gin route.
func TestAccessLogParity(t *testing.T) {
	core, observed := observer.New(zapcore.DebugLevel)
	logger, err := glog.NewWithName("access-test", glog.LevelDebug, zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
	require.NoError(t, err)
	router := gin.New()
	router.Use(NewLoggerMiddleware(WithLogger(logger), WithLevel(glog.LevelInfo.String())))
	router.Any("/foo", func(c *gin.Context) {
		c.Data(http.StatusCreated, "text/plain", []byte("ok"))
	})

	const traceID = "a:b:0:1"
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		req := httptest.NewRequest(method, "/foo?Api_Key=test-placeholder&keep=value", strings.NewReader("abc"))
		req.Header.Set(gutils.TracingKey.String(), traceID)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusCreated, rec.Code)
		require.Equal(t, traceID, rec.Header().Get(gutils.TracingKey.String()))

		entries := observed.TakeAll()
		require.Len(t, entries, 1)
		require.Equal(t, "201 "+method, entries[0].Message)
		require.Equal(t, zapcore.InfoLevel, entries[0].Level)
		fields := entries[0].ContextMap()
		require.Equal(t, traceID, fields["trace_id"])
		require.Equal(t, req.Host, fields["host"])
		require.Equal(t, req.RemoteAddr, fields["remote"])
		require.NotEmpty(t, fields["cost"])
		require.Equal(t, "2B", fields["response_size"])
		if method == http.MethodPost {
			require.Equal(t, "3B", fields["request_size"])
		} else {
			require.NotContains(t, fields, "request_size")
		}
		loggedURL, ok := fields["url"].(string)
		require.True(t, ok)
		parsedURL, err := url.Parse(loggedURL)
		require.NoError(t, err)
		require.Equal(t, "[REDACTED]", parsedURL.Query().Get("Api_Key"))
		require.Equal(t, "value", parsedURL.Query().Get("keep"))
		require.Equal(t, "test-placeholder", req.URL.Query().Get("Api_Key"), "the access log must not mutate the live request")
	}
}
