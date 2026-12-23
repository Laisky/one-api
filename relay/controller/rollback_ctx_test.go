package controller

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/graceful"
)

// TestRollbackPreConsumedUsesLiveContext verifies that the refund of a failed audio or
// video attempt, whose goroutine usually starts after the handler returned, runs on a
// context that the end of the request does not cancel. A cancelled one could abort the
// write and lose the refund.
func TestRollbackPreConsumedUsesLiveContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gate := make(chan struct{})
	observed := make(chan error, 1)
	refundGoroutineReleaseForTest, rollbackObservedCtxErrForTest = gate, func(err error) { observed <- err }
	t.Cleanup(func() { refundGoroutineReleaseForTest, rollbackObservedCtxErrForTest = nil, nil })

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	reqCtx, cancelReq := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest("POST", "/v1/audio/transcriptions", nil).WithContext(reqCtx)
	require.NoError(t, gmw.Ctx(c).Err(), "request context should start live")

	goRollbackPreConsumed(c, "audioRollbackPreConsumed", 0, 1207)
	cancelReq()
	require.Error(t, gmw.Ctx(c).Err(), "request context must be cancelled after handler returns")
	close(gate)

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDrain()
	require.NoError(t, graceful.Drain(drainCtx))
	select {
	case err := <-observed:
		require.NoError(t, err, "the refund must run on a context that outlives the request")
	default:
		t.Fatal("rollback goroutine did not record an observed context error")
	}
}
