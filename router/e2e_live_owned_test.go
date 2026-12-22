package router

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestE2EGPTLiveOwnedOperationsSelectTheirChannel drives the operations that need a
// channel of the caller's group through the production relay router: a fork, an accepted
// inbound call and a rejected one must reach the provider with the channel credential.
// These routes run without channel distribution, so nothing else resolves that group.
func TestE2EGPTLiveOwnedOperationsSelectTheirChannel(t *testing.T) {
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		if strings.HasSuffix(call.Path, "/reject") {
			return e2eReply{Status: http.StatusOK, ContentType: "application/json", Body: `{}`}
		}
		// Refusing the session keeps the wallet easy to check.
		return e2eReply{Status: http.StatusBadRequest, ContentType: "application/json",
			Body: `{"error":{"message":"fixture refusal","type":"invalid_request_error"}}`}
	}, e2eChannel{ID: 939705, Type: channeltype.OpenAI, Key: "sk-live-provider", BaseURL: e2eNativeOpenAIBase, Models: "gpt-live-1.2"})
	var channel model.Channel
	require.NoError(t, model.DB.First(&channel, 939705).Error)
	require.NoError(t, model.DB.Create(&model.LiveSession{ID: "row-source", ProviderSessionID: "live_source", State: model.LiveSessionSettled,
		Transport: model.LiveTransportWebRTC, UserID: e2eUserID, ChannelID: channel.Id, ChannelUUID: channel.UUID, ChannelType: channeltype.OpenAI,
		Model: "gpt-live-1.2", OriginModel: "gpt-live-1.2", GroupRatio: 1, StartedAtMs: time.Now().UTC().UnixMilli()}).Error)
	before := env.ledger(t)

	for _, tc := range []struct {
		path, body, message string
		code                int
	}{
		{"/v1/live/sessions/live_source/fork", `{"transport":{"type":"webrtc","sdp":"v=0"}}`, "fixture refusal", http.StatusBadRequest},
		{"/v1/live/sessions/live_incoming/accept", `{"session":{"model":"gpt-live-1.2"}}`, "fixture refusal", http.StatusBadRequest},
		{"/v1/live/sessions/live_incoming/reject", `{}`, "", http.StatusOK},
	} {
		t.Run(tc.path[strings.LastIndexByte(tc.path, '/')+1:], func(t *testing.T) {
			earlier := len(env.upstream.callsFor("sk-live-provider"))
			res := env.do(t, http.MethodPost, tc.path, tc.body, nil)
			require.Equal(t, tc.code, res.Code, res.Body)
			require.Contains(t, res.Body, tc.message)
			calls := env.upstream.callsFor("sk-live-provider")
			require.Len(t, calls, earlier+1)
			require.Equal(t, tc.path, calls[earlier].Path)
		})
	}
	after := env.ledger(t)
	require.Equal(t, before.UserQuota, after.UserQuota)
	require.Equal(t, before.TokenUsed, after.TokenUsed)
}
