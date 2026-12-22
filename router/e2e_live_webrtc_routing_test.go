package router

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestE2EGPTLiveWebRTCSessionCreateAdmission drives POST /v1/live/sessions
// through the production relay router: a body whose session.model is outside
// the token allow-list, a body without session.model and a non-JSON body are
// refused before any provider call or charge, and an allowed body passes token
// authentication and channel selection and reaches the WebRTC session handler
// instead of the unsupported-transport refusal.
func TestE2EGPTLiveWebRTCSessionCreateAdmission(t *testing.T) {
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		// Only the admitted request may reach the handler, which owns any
		// provider exchange; answer it with a provider refusal.
		return e2eReply{Status: http.StatusBadRequest, ContentType: "application/json",
			Body: `{"error":{"message":"fixture refusal","type":"invalid_request_error"}}`}
	}, e2eChannel{ID: 939704, Type: channeltype.OpenAI, Key: "sk-live-provider", BaseURL: e2eNativeOpenAIBase, Models: "gpt-live-1.2,gpt-live-1"})
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", e2eTokenID).Update("models", "gpt-live-1").Error)
	before := env.ledger(t)

	refused := []struct {
		name        string
		body        string
		header      http.Header
		code        int
		wantMessage string
	}{
		{"model outside allow-list", `{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":"v=0"}}`, nil,
			http.StatusForbidden, "does not have permission to use the model: gpt-live-1.2"},
		{"delegated model outside allow-list", `{"session":{"model":"gpt-live-1","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}},"transport":{"type":"webrtc","sdp":"v=0"}}`, nil,
			http.StatusBadRequest, "model_not_allowed"},
		{"missing session.model", `{"session":{},"transport":{"type":"webrtc","sdp":"v=0"}}`, nil,
			http.StatusBadRequest, "session.model"},
		{"non-JSON body", "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\n", http.Header{"Content-Type": []string{"application/sdp"}},
			http.StatusBadRequest, "JSON body"},
	}
	for _, tc := range refused {
		res := env.do(t, http.MethodPost, "/v1/live/sessions", tc.body, tc.header)
		require.Equal(t, tc.code, res.Code, "%s: %s", tc.name, res.Body)
		require.Contains(t, res.Body, tc.wantMessage, tc.name)
		require.NotContains(t, res.Body, "unsupported_live_transport", tc.name)
	}
	require.Zero(t, env.upstream.total(), "refused session creations must never reach the provider")
	after := env.ledger(t)
	require.Equal(t, before.TokenUsed, after.TokenUsed)
	require.Equal(t, before.UserQuota, after.UserQuota)

	res := env.do(t, http.MethodPost, "/v1/live/sessions", `{"session":{"model":"gpt-live-1"},"transport":{"type":"webrtc","sdp":"v=0"}}`, nil)
	require.Equal(t, http.StatusBadRequest, res.Code, res.Body)
	require.Contains(t, res.Body, "fixture refusal")
	require.Equal(t, 1, env.upstream.total())
	after = env.ledger(t)
	require.Equal(t, before.TokenUsed, after.TokenUsed)
	require.Equal(t, before.UserQuota, after.UserQuota)
	require.NotEqual(t, http.StatusUnauthorized, res.Code, res.Body)
	require.NotEqual(t, http.StatusForbidden, res.Code, res.Body)
	require.NotContains(t, res.Body, "unsupported_live_transport", "WebRTC session creation must reach RelayLiveWebRTCSession")
	require.NotContains(t, res.Body, "No available channels", "a native OpenAI channel serves the live endpoint")
}
