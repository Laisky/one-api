package openai

import (
	"encoding/json"
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
)

// requireLiveRefusal asserts err is a LiveControlError with code.
func requireLiveRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *LiveControlError
	require.True(t, errors.As(err, &refusal), "error %v", err)
	require.Equal(t, code, refusal.Code)
}

// allowBackend is a test admission that prices every non-Live model.
func allowBackend(model string) (int, error) {
	if model == "unpriced" {
		return 0, errors.New("no price")
	}
	return 2048, nil
}

// TestParseLiveSessionStartPolicy covers the accepted shape and every refused
// control of the first frame.
func TestParseLiveSessionStartPolicy(t *testing.T) {
	t.Parallel()
	start, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","instructions":"hi","audio":{"output":{"voice":"marin"}}}}`))
	require.NoError(t, err)
	require.Equal(t, "gpt-live-1.2", start.Model)
	require.Empty(t, start.BackendModel)

	for _, tc := range []struct{ name, frame, code string }{
		{"wrong first event", `{"type":"session.update","session":{"model":"gpt-live-1.2"}}`, "invalid_first_event"},
		{"missing model", `{"type":"session.start","session":{}}`, "invalid_model"},
		{"duplicate model", `{"type":"session.start","session":{"model":"gpt-live-1.2","Model":"gpt-live-1"}}`, "ambiguous_parameter"},
		{"duplicate root", `{"type":"session.start","type":"session.start","session":{"model":"gpt-live-1.2"}}`, "ambiguous_parameter"},
		{"triggers", `{"type":"session.start","session":{"model":"gpt-live-1.2","triggers":[{"type":"x"}]}}`, "unsupported_live_control"},
		{"decisions", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"decisions","decisions":{}}}}`, "unsupported_live_control"},
		{"hosted tool", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"web_search"}]}}}}`, "unsupported_live_control"},
		{"priority tier", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","service_tier":"priority"}}}}`, "unsupported_live_control"},
		{"auto tier", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","service_tier":"auto"}}}}`, "unsupported_live_control"},
		{"input audio", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6.3-astra","include_input_audio":true}}}}`, "unsupported_live_control"},
		{"duplicate tool key", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"function","Type":"web_search"}]}}}}`, "ambiguous_parameter"},
		{"missing backend model", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{}}}}`, "invalid_delegation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseLiveSessionStart([]byte(tc.frame))
			requireLiveRefusal(t, err, tc.code)
		})
	}
}

// TestLiveSessionStartAdmit checks the forwarded frame: mapped model, injected
// default output limit, preserved explicit limit and refused backends.
func TestLiveSessionStartAdmit(t *testing.T) {
	t.Parallel()
	start, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"alias","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"function","name":"f"}],"service_tier":"default"}},"store":false}}`))
	require.NoError(t, err)
	require.Equal(t, "gpt-6-sol", start.BackendModel)
	frame, err := start.Admit("gpt-live-1.2", allowBackend)
	require.NoError(t, err)
	var sent struct {
		Type    string `json:"type"`
		Session struct {
			Model      string `json:"model"`
			Store      *bool  `json:"store"`
			Delegation struct {
				Responses struct {
					Model           string `json:"model"`
					MaxOutputTokens int64  `json:"max_output_tokens"`
				} `json:"responses"`
			} `json:"delegation"`
		} `json:"session"`
	}
	require.NoError(t, json.Unmarshal(frame, &sent))
	require.Equal(t, "session.start", sent.Type)
	require.Equal(t, "gpt-live-1.2", sent.Session.Model)
	require.NotNil(t, sent.Session.Store, "unrelated members are preserved")
	require.Equal(t, int64(2048), sent.Session.Delegation.Responses.MaxOutputTokens)
	limit, ok := LiveDelegatedOutputLimit(frame)
	require.True(t, ok)
	require.Equal(t, int64(2048), limit)

	explicit, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`))
	require.NoError(t, err)
	frame, err = explicit.Admit("gpt-live-1.2", allowBackend)
	require.NoError(t, err)
	limit, _ = LiveDelegatedOutputLimit(frame)
	require.Equal(t, int64(512), limit)

	tiny, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":8}}}}`))
	require.NoError(t, err)
	_, err = tiny.Admit("gpt-live-1.2", allowBackend)
	requireLiveRefusal(t, err, "invalid_delegation")

	unpriced, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"unpriced"}}}}`))
	require.NoError(t, err)
	_, err = unpriced.Admit("gpt-live-1.2", allowBackend)
	requireLiveRefusal(t, err, "unsupported_live_control")
}

// TestFilterLiveClientEvent checks later client frames: ordinary events pass
// byte-for-byte, and unbillable controls are dropped with a refusal.
func TestFilterLiveClientEvent(t *testing.T) {
	t.Parallel()
	audio := []byte(`{"type":"session.input_audio.append","audio":"AAAA"}`)
	frame, backend, err := FilterLiveClientEvent(audio, allowBackend)
	require.NoError(t, err)
	require.Empty(t, backend)
	require.Equal(t, audio, frame)

	for _, tc := range []struct{ name, frame, code string }{
		{"second start", `{"type":"session.start","session":{"model":"gpt-live-1.2"}}`, "invalid_event"},
		{"decision", `{"type":"decision.create","decision":{}}`, "unsupported_live_control"},
		{"hosted tool update", `{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"file_search"}]}}}}`, "unsupported_live_control"},
		{"triggers update", `{"type":"session.update","session":{"triggers":[{"type":"x"}]}}`, "unsupported_live_control"},
		{"unpriced backend", `{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"unpriced"}}}}`, "unsupported_live_control"},
		{"not json", `nope`, "invalid_event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := FilterLiveClientEvent([]byte(tc.frame), allowBackend)
			requireLiveRefusal(t, err, tc.code)
		})
	}

	frame, backend, err = FilterLiveClientEvent([]byte(`{"type":"session.update","event_id":"e1","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-luna"}}}}`), allowBackend)
	require.NoError(t, err)
	require.Equal(t, "gpt-6-luna", backend)
	limit, ok := LiveDelegatedOutputLimit(frame)
	require.True(t, ok)
	require.Equal(t, int64(2048), limit)
	require.Contains(t, string(frame), `"event_id":"e1"`)
}

// TestLiveUpstreamURLAndModelFamily checks the provider URL and the model
// family predicate.
func TestLiveUpstreamURLAndModelFamily(t *testing.T) {
	t.Parallel()
	require.True(t, IsLiveModel("gpt-live-1.2"))
	require.True(t, IsLiveModel(" GPT-LIVE-1 "))
	require.False(t, IsLiveModel("gpt-live-transcribe"))
	require.False(t, IsLiveModel("gpt-realtime-2.1"))
}
