package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/stdwebhook"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const e2eLiveWebhookSecret = "whsec_ZTJlLWxpdmUtd2ViaG9vay1zaWduaW5nLXNlY3JldA=="

// deliverLiveWebhook posts a signed webhook without credentials, as the provider does.
// Parameters: t owns assertions, channelUUID names the endpoint, body is the payload and
// header adds request headers. Returns: the client result.
func deliverLiveWebhook(t *testing.T, env *e2eEnv, channelUUID, body string, header http.Header) e2eResult {
	t.Helper()
	key, err := stdwebhook.ParseSecret(e2eLiveWebhookSecret)
	require.NoError(t, err)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	request := httptest.NewRequest(http.MethodPost, "/v1/live/webhooks/"+channelUUID, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("webhook-id", "wh_1")
	request.Header.Set("webhook-timestamp", timestamp)
	request.Header.Set("webhook-signature", stdwebhook.Sign(key, "wh_1", timestamp, []byte(body)))
	for name, values := range header {
		request.Header[http.CanonicalHeaderKey(name)] = values
	}
	recorder := httptest.NewRecorder()
	env.engine.ServeHTTP(recorder, request)
	return e2eResult{Code: recorder.Code, Body: recorder.Body.String(), Header: recorder.Header()}
}

// TestE2EGPTLiveTicketsThroughTheRouter drives the webhook, ticket creation and refresh
// through the production relay router: the public endpoint verifies the bytes it was sent,
// also when a header asks for them to be decoded, and the ticket routes resolve their
// channel and the caller's group by themselves.
func TestE2EGPTLiveTicketsThroughTheRouter(t *testing.T) {
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		return e2eReply{Status: http.StatusCreated, ContentType: "application/json",
			Body: fmt.Sprintf(`{"id":"lvc_1","expires_at":%d,"transport":{"type":"webrtc","sdp":"v=0"}}`, time.Now().Add(time.Hour).Unix())}
	}, e2eChannel{ID: 939706, Type: channeltype.OpenAI, Key: "sk-live-tickets", BaseURL: e2eNativeOpenAIBase, Models: "gpt-live-1.2",
		Config: `{"live_webhook_secret":"` + e2eLiveWebhookSecret + `"}`})
	var channel model.Channel
	require.NoError(t, model.DB.First(&channel, 939706).Error)
	before := env.ledger(t)
	ticket := `{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":"v=0"},"app":{"room":"blue"}}`

	res := env.post(t, "/v1/live/connections", ticket)
	require.Equal(t, http.StatusServiceUnavailable, res.Code, res.Body)
	require.Contains(t, res.Body, "live_webhook_not_ready")

	// The payload has the shape of a Chat Completions request and duplicate members, and a
	// header claims a compression that it does not have. Nothing may read or change it.
	event := `{ "type":"live.transport.connected","model":"x","messages":[], "data":{"session_id":"live_sample","type":"webrtc"},"created_at":1,"created_at":2 }`
	require.Equal(t, http.StatusUnauthorized, deliverLiveWebhook(t, env, channel.UUID, event, http.Header{"Webhook-Id": {"wh_2"}}).Code)
	res = deliverLiveWebhook(t, env, channel.UUID, event, http.Header{"Content-Encoding": {"gzip"}, "Origin": {"https://example.com"}})
	require.Equal(t, http.StatusOK, res.Code, res.Body)
	require.Empty(t, res.Header.Get("Access-Control-Allow-Origin"), "browsers have no business here")

	res = env.post(t, "/v1/live/connections", ticket)
	require.Equal(t, http.StatusCreated, res.Code, res.Body)
	res = env.post(t, "/v1/live/connections/lvc_1", ticket)
	require.Equal(t, http.StatusCreated, res.Code, res.Body)
	res = env.post(t, "/v1/live/connections", `{"transport":{"type":"webrtc","sdp":"v=0"}}`)
	require.Equal(t, http.StatusBadRequest, res.Code, res.Body)
	require.Contains(t, res.Body, "cannot meter")
	calls := env.upstream.callsFor("sk-live-tickets")
	require.Len(t, calls, 2)
	require.Equal(t, "/v1/live/connections", calls[0].Path)
	require.Equal(t, "/v1/live/connections/lvc_1", calls[1].Path)
	require.Equal(t, before, env.ledger(t), "tickets cost nothing")
	var tickets []model.LiveConnection
	require.NoError(t, model.DB.Find(&tickets).Error)
	require.Len(t, tickets, 2)
	raw, err := json.Marshal(calls)
	require.NoError(t, err)
	for _, row := range tickets {
		require.Contains(t, string(raw), row.ID, "the provider returns the reference in its webhook")
	}
}
