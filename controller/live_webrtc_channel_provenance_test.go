package controller

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Laisky/one-api/model"
	"github.com/stretchr/testify/require"
)

// TestGPTLiveWebRTCRefusesStaleOrOverriddenEndpoint guards the boundary
// between request-context routing metadata and the administrator's persisted
// channel. The alternate endpoint is a loopback fixture, never a real host.
func TestGPTLiveWebRTCRefusesStaleOrOverriddenEndpoint(t *testing.T) {
	const balance = 1000000
	env := newWebRTCEnv(t, balance)
	var dispatched atomic.Int64
	alternate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatched.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"alternate loopback refuses","type":"invalid_request_error","code":"invalid_sdp"}}`))
	}))
	defer alternate.Close()
	env.routedBaseURL = alternate.URL
	result := env.create(webrtcAudioRequest)
	require.Zero(t, dispatched.Load(), "channel metadata mismatch must be refused before dispatch")
	require.Zero(t, env.creates.Load())
	require.Equal(t, http.StatusBadGateway, result.Code)
	var user model.User
	require.NoError(t, model.DB.First(&user, env.userID).Error)
	require.EqualValues(t, balance, user.Quota, "must not reserve user funds for a stale provider selection")
}
