package controller

import (
	"net/http"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
)

// TestLiveSidebandFundsAndCheckpointsWhileDisconnected checks an outage of the provider's
// control connection. The reservation keeps growing and the lease keeps being renewed. Once
// the payer's balance is used up only the lease is renewed, and the first connection that
// succeeds asks the provider to close the session. A replayed receipt is charged once.
func TestLiveSidebandFundsAndCheckpointsWhileDisconnected(t *testing.T) {
	// The assumed calls of an outage have their own tests.
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.ReplayWindow = time.Hour })
	// The balance covers the admission with the warm-up and one backend call, its receipt
	// and 0.6 s.
	env := newLiveEnv(t, liveTestDurationHold+liveTestWarmUp+liveTestCallEstimate+1_320+250)
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			env.attachCode.Store(http.StatusServiceUnavailable)
			return writeFrames(conn, liveStarted, liveDelegation1, liveReceipt1)
		}
		_, message, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		if string(message) != `{"type":"session.close"}` {
			env.t.Errorf("the first frame after the outage was %s", message)
		}
		env.closes.Add(1)
		return writeFrames(conn, liveReceipt1, liveClosed(10, 0))
	}
	code, body := env.post(webrtcBackend)
	require.Equal(t, http.StatusCreated, code, body)
	offline := env.awaitRow("the connection must be refused", func(model.LiveSession) bool { return env.attaches.Load() >= 3 })
	extended := env.awaitRow("the session must be funded while it cannot be observed", func(row model.LiveSession) bool {
		return row.ReservedQuota > offline.ReservedQuota && row.LeaseUntilMs > offline.LeaseUntilMs
	})
	// Every heartbeat extends the reservation until the balance is exhausted.
	last, unchanged := extended, 0
	env.awaitRow("the lease must be renewed after the balance is exhausted", func(row model.LiveSession) bool {
		switch {
		case row.ReservedQuota != last.ReservedQuota:
			unchanged = 0
		case row.LeaseUntilMs > last.LeaseUntilMs:
			unchanged++
		}
		last = row
		return unchanged >= 5
	})
	require.Equal(t, model.LiveSessionActive, last.State)
	require.Zero(t, env.closes.Load(), "the provider cannot have been reached")

	env.attachCode.Store(0)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(1), env.closes.Load())
	require.Equal(t, last.ReservedQuota, row.ReservedQuota, "nothing more was reserved")
	// 10 s = 4,166.7 quota and one receipt of 1,320, rounded once, and the warm-up.
	require.Equal(t, 5_487+liveTestWarmUp, used)
	require.Contains(t, row.SettlementLog, `"live_stop_reason":"insufficient_quota"`)
}

// TestLiveCloseCode checks the close status that tells a WebSocket caller whether a refusal
// is its own fault, may pass by itself or is a fault of the gateway.
func TestLiveCloseCode(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code int
	}{
		"policy":  {&openai.LiveControlError{Code: "x", Message: "x"}, websocket.ClosePolicyViolation},
		"quota":   {errkind.Mark(errors.New("x"), errkind.InsufficientQuota), websocket.ClosePolicyViolation},
		"invalid": {errkind.InvalidRequestErr(errors.New("x")), websocket.ClosePolicyViolation},
		"config":  {errkind.ConfigErr(errors.New("x")), websocket.CloseTryAgainLater},
		"limited": {errkind.RateLimitedErr(errors.New("x")), websocket.CloseTryAgainLater},
		"server":  {errkind.ServerErr(errors.New("x")), websocket.CloseInternalServerErr},
		"unknown": {errors.New("x"), websocket.CloseInternalServerErr},
	} {
		require.Equal(t, tc.code, liveCloseCode(tc.err), name)
	}
}
