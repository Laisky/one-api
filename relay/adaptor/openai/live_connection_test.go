package openai

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

const liveConnectionBody = `{"session":{"model":"alias"},"transport":{"type":"webrtc","sdp":"v=0\r\nm=video 9 X 1\r\na=sendonly\r\n","dcid":7},"app":{"room":"blue","n":1}}`

// TestLiveConnectionRequestAdmit checks the provider request of a ticket: the caller's
// metadata and transport are kept, the reference is added and the data channel is locked.
func TestLiveConnectionRequestAdmit(t *testing.T) {
	t.Parallel()
	request, err := ParseLiveConnectionRequest([]byte(liveConnectionBody))
	require.NoError(t, err)
	require.True(t, request.OfferHasVideo)
	body, err := request.Admit("gpt-live-1.2", testLivePolicy(nil), "lc_1")
	require.NoError(t, err)
	var sent struct {
		App       json.RawMessage `json:"app"`
		Transport struct {
			SDP  string `json:"sdp"`
			DCID int    `json:"dcid"`
		} `json:"transport"`
		Session struct {
			Model  string `json:"model"`
			Client struct {
				DataChannel struct {
					Events []string `json:"allowed_client_events"`
				} `json:"data_channel"`
			} `json:"client"`
		} `json:"session"`
	}
	require.NoError(t, json.Unmarshal(body, &sent))
	require.JSONEq(t, `{"room":"blue","n":1,"one_api_ticket":"lc_1"}`, string(sent.App))
	require.Equal(t, 7, sent.Transport.DCID)
	require.Contains(t, sent.Transport.SDP, "m=video")
	require.Equal(t, "gpt-live-1.2", sent.Session.Model)
	require.NotEmpty(t, sent.Session.Client.DataChannel.Events)

	request, err = ParseLiveConnectionRequest([]byte(`{"session":{"model":"alias"},"transport":{"type":"webrtc","sdp":"v=0"},"app":null}`))
	require.NoError(t, err)
	body, err = request.Admit("gpt-live-1.2", testLivePolicy(nil), "lc_2")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &sent))
	require.JSONEq(t, `{"one_api_ticket":"lc_2"}`, string(sent.App))
}

// TestParseLiveConnectionRequestRefusals checks requests whose session the gateway could
// not meter or could not recognise.
func TestParseLiveConnectionRequestRefusals(t *testing.T) {
	t.Parallel()
	transport := `"transport":{"type":"webrtc","sdp":"v=0"}`
	for name, tc := range map[string]struct{ body, code string }{
		"server startup":     {`{` + transport + `}`, "unsupported_live_startup"},
		"null session":       {`{"session":null,` + transport + `}`, "unsupported_live_startup"},
		"call":               {`{"session":{"model":"m"},"transport":{"type":"sip","destination":"+1"}}`, "unsupported_live_transport"},
		"reference taken":    {`{"session":{"model":"m"},"app":{"one_api_ticket":null},` + transport + `}`, "invalid_app"},
		"app is not a map":   {`{"session":{"model":"m"},"app":[1],` + transport + `}`, "invalid_event"},
		"ambiguous app keys": {`{"session":{"model":"m"},"app":{"a":1},"App":{"one_api_ticket":"x"},` + transport + `}`, "ambiguous_parameter"},
	} {
		_, err := ParseLiveConnectionRequest([]byte(tc.body))
		var refusal *LiveControlError
		require.ErrorAs(t, err, &refusal, name)
		require.Equal(t, tc.code, refusal.Code, name)
	}
}

// TestParseLiveConnectionAnswer checks which provider answers name a usable ticket, and
// that the caller never sees the gateway's reference in an echoed app.
func TestParseLiveConnectionAnswer(t *testing.T) {
	t.Parallel()
	plain := `{"id":"lvc_1","expires_at":1800000000,"transport":{"type":"webrtc","sdp":"v=0"},"new":1}`
	answer, err := ParseLiveConnectionAnswer([]byte(plain))
	require.NoError(t, err)
	require.Equal(t, "lvc_1", answer.ID)
	require.Equal(t, int64(1_800_000_000_000), answer.ExpiresAtMs)
	require.Equal(t, plain, string(answer.Raw), "an answer without the reference is passed on unchanged")
	answer, err = ParseLiveConnectionAnswer([]byte(`{"id":"lvc_1","app":{"room":"blue","one_api_ticket":"lc_1"},"transport":{"sdp":"v=0"}}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"lvc_1","app":{"room":"blue"},"transport":{"sdp":"v=0"}}`, string(answer.Raw))
	require.Zero(t, answer.ExpiresAtMs)
	for _, unusable := range []string{``, `[]`, `{"transport":{"sdp":"v=0"}}`, `{"id":"../x","transport":{"sdp":"v=0"}}`, `{"id":"lvc_1","transport":{}}`} {
		_, err := ParseLiveConnectionAnswer([]byte(unusable))
		require.Error(t, err, unusable)
	}
}

// TestParseLiveConnectedEvent checks how webhook payloads are read.
func TestParseLiveConnectedEvent(t *testing.T) {
	t.Parallel()
	event, err := ParseLiveConnectedEvent([]byte(`{"type":"live.transport.connected","created_at":1800000000,"data":{"session_id":"live_1","type":"webrtc","app":{"one_api_ticket":"lc_1","room":"blue"}}}`))
	require.NoError(t, err)
	require.True(t, event.Connected)
	require.Equal(t, "live_1", event.SessionID)
	require.Equal(t, "lc_1", event.Ticket)
	require.Equal(t, int64(1_800_000_000), event.CreatedAt.Unix())
	for _, other := range []string{`{"type":"live.transport.connected","data":{"session_id":"live_1","app":null}}`,
		`{"type":"live.transport.connected","data":{"session_id":"live_1","app":"text"}}`,
		`{"type":"live.transport.connected","data":{"session_id":"live_1","app":{"one_api_ticket":5}}}`} {
		event, err = ParseLiveConnectedEvent([]byte(other))
		require.NoError(t, err, other)
		require.True(t, event.Connected, other)
		require.Empty(t, event.Ticket, other)
		require.True(t, event.CreatedAt.IsZero(), other)
	}
	event, err = ParseLiveConnectedEvent([]byte(`{"type":"response.completed","data":[1]}`))
	require.NoError(t, err)
	require.False(t, event.Connected)
	for _, unreadable := range []string{`x`, `[]`, `{"type":"live.transport.connected","data":[]}`} {
		_, err = ParseLiveConnectedEvent([]byte(unreadable))
		require.Error(t, err, unreadable)
	}
}
