package aiproxy

import (
	"errors"
	"net/http"
	"testing"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
	"github.com/Laisky/one-api/relay/model"
)

// TestHandlerTransportFailures checks the errors and the kept usage of a broken transport.
func TestHandlerTransportFailures(t *testing.T) {
	chat := func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
		return Handler(c, resp, 3, "fixture")
	}
	handlertest.RunBrokenAnswers(t, "aiproxy.Handler", chat)
	handlertest.RunLostClient(t, "aiproxy.Handler", "{}", chat)
	handlertest.RunUnclosableStream(t, "aiproxy.StreamHandler", func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
		return StreamHandler(c, resp, 3, "fixture")
	})
}

// TestStreamReadFailure checks the error of a stream that breaks.
func TestStreamReadFailure(t *testing.T) {
	c, _ := handlertest.NewContext()
	cause := &handlertest.Failure{}
	failure, _ := StreamHandler(c, &http.Response{Body: &handlertest.Body{ReadErr: cause}, Header: make(http.Header)}, 3, "fixture")
	handlertest.RequireFailure(t, failure, "read_stream_failed", nil, "LineReader")
	require.ErrorIs(t, failure.RawError, cause)
	require.Equal(t, "read SSE line: "+cause.Error(), failure.Message)
}

// TestStreamReadAndCloseFailure preserves close-error precedence while recording
// the separate read error that cannot be returned to the caller.
func TestStreamReadAndCloseFailure(t *testing.T) {
	readErr, closeErr := errors.New("synthetic read failure secret-token-123"), errors.New("synthetic close failure")
	core, logs := observer.New(zapcore.DebugLevel)
	lg, err := glog.NewWithName("aiproxy-test", glog.LevelDebug, zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
	require.NoError(t, err)
	c, _ := handlertest.NewContext()
	gmw.SetLogger(c, lg)
	failure, usage := StreamHandler(c, &http.Response{Body: &handlertest.Body{ReadErr: readErr, CloseErr: closeErr}, Header: make(http.Header)}, 3, "fixture")
	handlertest.RequireFailure(t, failure, "close_response_body_failed", closeErr, "aiproxy.StreamHandler")
	require.Nil(t, usage)
	entries := logs.FilterMessage("error reading stream response").All()
	require.Len(t, entries, 1)
	require.Equal(t, "[REDACTED]", entries[0].ContextMap()["error"])
	require.Equal(t, zapcore.WarnLevel, entries[0].Level)
}
