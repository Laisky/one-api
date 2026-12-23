package openai

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// requireLiveRefusal asserts err is a LiveControlError with code.
func requireLiveRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *LiveControlError
	require.True(t, errors.As(err, &refusal), "error %v", err)
	require.Equal(t, code, refusal.Code)
}

// testLivePolicy admits every backend except "unpriced", an unknown tier and MCP
// tools, and records each admission. Parameters: seen receives the requests.
// Returns: a policy that also admits Decisions with the published model.
func testLivePolicy(seen *[]LiveBackendRequest) *LiveSessionPolicy {
	return NewLiveSessionPolicy(func(request LiveBackendRequest) (LiveBackendGrant, error) {
		if seen != nil {
			*seen = append(*seen, request)
		}
		if request.Model == "unpriced" || request.ServiceTier == "scale" || slices.Contains(request.Tools, "mcp") {
			return LiveBackendGrant{}, errors.New("no price")
		}
		return LiveBackendGrant{Model: strings.TrimPrefix(request.Model, "alias-"), MaxOutputTokens: 2048}, nil
	}, func(model string) error {
		if model != "gpt-6-luna" {
			return errors.New("no price")
		}
		return nil
	})
}

// sentLiveSettings decodes the delegated settings of a forwarded frame.
func sentLiveSettings(t *testing.T, frame []byte) map[string]any {
	t.Helper()
	var sent struct {
		Session struct {
			Delegation struct {
				Responses map[string]any `json:"responses"`
			} `json:"delegation"`
		} `json:"session"`
	}
	require.NoError(t, json.Unmarshal(frame, &sent))
	return sent.Session.Delegation.Responses
}

// TestLiveSessionStartRefusals covers every refused control of the first frame.
func TestLiveSessionStartRefusals(t *testing.T) {
	t.Parallel()
	responses := func(settings string) string {
		return `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":` + settings + `}}}`
	}
	for _, tc := range []struct{ name, frame, code string }{
		{"wrong first event", `{"type":"session.update","session":{"model":"gpt-live-1.2"}}`, "invalid_first_event"},
		{"missing model", `{"type":"session.start","session":{}}`, "invalid_model"},
		{"duplicate model", `{"type":"session.start","session":{"model":"gpt-live-1.2","Model":"gpt-live-1"}}`, "ambiguous_parameter"},
		{"duplicate root", `{"type":"session.start","type":"session.start","session":{"model":"gpt-live-1.2"}}`, "ambiguous_parameter"},
		{"unpriced decisions", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"decisions","decisions":{"model":"gpt-6-sol"}}}}`, "unsupported_live_control"},
		{"unknown delegation", `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"agents"}}}`, "invalid_delegation"},
		{"unpriced backend", responses(`{"model":"unpriced"}`), "unsupported_live_control"},
		{"unpriced tier", responses(`{"model":"gpt-6-sol","service_tier":"scale"}`), "unsupported_live_control"},
		{"unpriced tool", responses(`{"model":"gpt-6-sol","tools":[{"type":"mcp"}]}`), "unsupported_live_control"},
		{"duplicate tool key", responses(`{"model":"gpt-6-sol","tools":[{"type":"function","Type":"web_search"}]}`), "ambiguous_parameter"},
		{"tool without type", responses(`{"model":"gpt-6-sol","tools":[{"name":"x"}]}`), "invalid_delegation"},
		{"missing backend model", responses(`{}`), "invalid_delegation"},
		{"tiny output limit", responses(`{"model":"gpt-6-sol","max_output_tokens":8}`), "invalid_delegation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, err := ParseLiveSessionStart([]byte(tc.frame))
			if err == nil {
				_, err = start.Admit("gpt-live-1.2", testLivePolicy(nil))
			}
			requireLiveRefusal(t, err, tc.code)
		})
	}
	start, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","triggers":[{"type":"x"}]}}`))
	require.NoError(t, err)
	_, err = start.Admit("gpt-live-1.2", NewLiveSessionPolicy(nil, nil))
	requireLiveRefusal(t, err, "unsupported_live_control")
}

// TestLiveSessionStartAdmit checks the forwarded frame: mapped model, injected
// default output limit and explicit tier, preserved explicit values, and the
// settings funding uses.
func TestLiveSessionStartAdmit(t *testing.T) {
	t.Parallel()
	var seen []LiveBackendRequest
	policy := testLivePolicy(&seen)
	start, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"alias","triggers":[{"type":"input_transcript.delta"}],"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","include_input_audio":true,"tools":[{"type":"function","name":"f"},{"type":"web_search"}]}},"store":false}}`))
	require.NoError(t, err)
	require.Equal(t, "alias", start.Model)
	frame, err := start.Admit("gpt-live-1.2", policy)
	require.NoError(t, err)
	require.Equal(t, []LiveBackendRequest{{Model: "gpt-6-sol", ServiceTier: "default", Tools: []string{"web_search"},
		ToolDeclarations: json.RawMessage(`[{"type":"function","name":"f"},{"type":"web_search"}]`)}}, seen)
	require.Contains(t, string(frame), `"store":false`, "unrelated members are preserved")
	require.Contains(t, string(frame), `"model":"gpt-live-1.2"`)
	settings := sentLiveSettings(t, frame)
	require.EqualValues(t, 2048, settings["max_output_tokens"])
	require.Equal(t, "default", settings["service_tier"], "the provider project's own default tier must not apply silently")
	require.Equal(t, realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 2048, ServiceTier: "default"}, policy.Backend())

	explicit, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512,"service_tier":"priority"}}}}`))
	require.NoError(t, err)
	policy = testLivePolicy(nil)
	_, err = explicit.Admit("gpt-live-1.2", policy)
	require.NoError(t, err)
	require.Equal(t, realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 512, ServiceTier: "priority"}, policy.Backend())
}

// TestLiveClientEventRefusals checks later client frames: ordinary events pass
// byte-for-byte and unbillable or disguised controls are dropped with a refusal.
func TestLiveClientEventRefusals(t *testing.T) {
	t.Parallel()
	policy := testLivePolicy(nil)
	audio := []byte(`{"type":"session.input_audio.append","audio":"AAAA"}`)
	event, err := policy.FilterClientEvent(audio)
	require.NoError(t, err)
	require.Equal(t, LiveClientEvent{Type: "session.input_audio.append", Frame: audio}, event)
	_, err = policy.FilterClientEvent([]byte(`{"type":"decision.create","event_id":"d1"}`))
	require.NoError(t, err)

	for _, tc := range []struct{ name, frame, code string }{
		{"second start", `{"type":"session.start","session":{"model":"gpt-live-1.2"}}`, "invalid_event"},
		{"warm after start", `{"type":"session.warm","session":{}}`, "invalid_event"},
		{"disguised update", `{"type":"session.input_audio.append","Type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"unpriced"}}}}`, "ambiguous_parameter"},
		{"repeated type", `{"type":"session.close","type":"session.update"}`, "ambiguous_parameter"},
		{"unpriced tool update", `{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"mcp"}]}}}}`, "unsupported_live_control"},
		{"unpriced backend", `{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"unpriced"}}}}`, "unsupported_live_control"},
		{"late input audio", `{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","include_input_audio":true}}}}`, "invalid_delegation"},
		{"model change", `{"type":"session.update","session":{"model":"gpt-live-9"}}`, "invalid_model"},
		{"sparse settings without a delegation", `{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"tools":[]}}}}`, "invalid_delegation"},
		{"missing type", `{"session":{}}`, "invalid_event"},
		{"not json", `nope`, "invalid_event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := policy.FilterClientEvent([]byte(tc.frame))
			requireLiveRefusal(t, err, tc.code)
		})
	}
}

// TestLiveSparseSessionUpdate checks that an update naming only some delegated
// settings is judged with, and funded from, the settings it leaves in force.
func TestLiveSparseSessionUpdate(t *testing.T) {
	t.Parallel()
	var seen []LiveBackendRequest
	policy := testLivePolicy(&seen)
	start, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`))
	require.NoError(t, err)
	_, err = start.Admit("gpt-live-1.2", policy)
	require.NoError(t, err)
	update := func(settings string) map[string]any {
		event, err := policy.FilterClientEvent([]byte(`{"type":"session.update","event_id":"e1","session":{"delegation":{"type":"responses","responses":` + settings + `}}}`))
		require.NoError(t, err, settings)
		require.Contains(t, string(event.Frame), `"event_id":"e1"`)
		return sentLiveSettings(t, event.Frame)
	}

	sent := update(`{"tools":[{"type":"web_search"}]}`)
	declared := json.RawMessage(`[{"type":"web_search"}]`)
	require.Equal(t, LiveBackendRequest{Model: "gpt-6-sol", ServiceTier: "default", Tools: []string{"web_search"}, ToolDeclarations: declared}, seen[len(seen)-1])
	require.NotContains(t, sent, "max_output_tokens", "the caller's own limit stays in force")
	require.NotContains(t, sent, "model")
	require.EqualValues(t, 512, policy.Backend().MaxOutput)

	update(`{"service_tier":"priority"}`)
	require.Equal(t, LiveBackendRequest{Model: "gpt-6-sol", ServiceTier: "priority", Tools: []string{"web_search"}, ToolDeclarations: declared}, seen[len(seen)-1],
		"the tools configured earlier are judged with the new tier")

	_, err = policy.FilterClientEvent([]byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"unpriced"}}}}`))
	requireLiveRefusal(t, err, "unsupported_live_control")
	require.Equal(t, "gpt-6-sol", policy.Backend().Model, "a refused update changes nothing")

	require.NotContains(t, update(`{"model":"gpt-6-luna"}`), "max_output_tokens", "the caller's own limit stays with a new model")
	require.EqualValues(t, 512, policy.Backend().MaxOutput)
	require.Equal(t, "gpt-6-terra", update(`{"model":"alias-gpt-6-terra"}`)["model"], "the channel's model mapping applies")
	require.Equal(t, "gpt-6-terra", policy.Backend().Model, "funding uses the provider's model name")
	require.EqualValues(t, 2048, update(`{"max_output_tokens":null}`)["max_output_tokens"], "removing the limit restores the default")
	require.EqualValues(t, 2048, update(`{"model":"gpt-6-sol"}`)["max_output_tokens"], "a new model gets its own default limit")
	_, err = policy.FilterClientEvent([]byte(`{"type":"session.update","session":{"delegation":{"type":"client"}}}`))
	require.NoError(t, err)
	require.Empty(t, policy.Backend().Model)
}

// TestLiveCreateRequestPolicy checks session creation: the browser data channel is
// locked, Decisions events join only when billable, and other transports are
// refused.
func TestLiveCreateRequestPolicy(t *testing.T) {
	t.Parallel()
	allowed := func(body string, policy *LiveSessionPolicy) []any {
		request, err := ParseLiveCreateRequest([]byte(body))
		require.NoError(t, err)
		sent, err := request.Admit("gpt-live-1.2", policy)
		require.NoError(t, err)
		var decoded struct {
			Session struct {
				Client struct {
					DataChannel struct {
						Allowed []any `json:"allowed_client_events"`
					} `json:"data_channel"`
				} `json:"client"`
			} `json:"session"`
		}
		require.NoError(t, json.Unmarshal(sent, &decoded))
		return decoded.Session.Client.DataChannel.Allowed
	}
	body := `{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":"v=0"}}`
	require.NotContains(t, allowed(body, testLivePolicy(nil)), "session.update")
	require.Contains(t, allowed(body, testLivePolicy(nil)), "decision.create")
	require.NotContains(t, allowed(body, NewLiveSessionPolicy(nil, nil)), "decision.create")
	require.Equal(t, []any{"session.close"}, allowed(`{"session":{"model":"gpt-live-1.2","client":{"data_channel":{"allowed_client_events":["session.update","session.close"]}}},"transport":{"type":"webrtc","sdp":"v=0"}}`, testLivePolicy(nil)))
	for _, transport := range []string{`{"type":"webrtc","sdp":""}`, `{"type":"carrier-pigeon"}`, `{"type":7}`} {
		_, err := ParseLiveCreateRequest([]byte(`{"session":{"model":"gpt-live-1.2"},"transport":` + transport + `}`))
		require.Error(t, err, transport)
	}
}

// TestLiveSDPVideoDirection checks when a session carries billable video input,
// including session-level directions and bundled sections offered on port 0.
func TestLiveSDPVideoDirection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sdp       string
		offers, accepts bool
	}{
		{"send only", "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 102\r\na=sendonly\r\n", true, false},
		{"receive only", "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 102\r\na=recvonly\r\n", false, true},
		{"default is both", "v=0\nm=video 9 UDP/TLS/RTP/SAVPF 102\n", true, true},
		{"session default", "v=0\r\na=recvonly\r\nm=audio 9 X 1\r\nm=video 9 X 102\r\n", false, true},
		{"session inactive", "v=0\r\na=inactive\r\nm=audio 9 X 1\r\nm=video 9 X 102\r\n", false, false},
		{"session send only", "v=0\r\na=sendonly\r\nm=audio 9 X 1\r\nm=video 9 X 102\r\n", true, false},
		{"media overrides session", "v=0\r\na=inactive\r\nm=video 9 X 102\r\na=sendrecv\r\n", true, true},
		{"media switches off", "v=0\r\na=sendrecv\r\nm=audio 9 X 1\r\nm=video 9 X 102\r\na=inactive\r\n", false, false},
		{"disabled", "v=0\r\nm=video 0 X 102\r\na=sendrecv\r\n", false, false},
		{"disabled with port count", "v=0\r\nm=video 0/2 X 102\r\n", false, false},
		{"bundle only offer", "v=0\r\nm=video 0 X 102\r\na=bundle-only\r\na=sendonly\r\n", true, false},
		{"audio only", "v=0\r\nm=audio 9 X 111\r\na=sendrecv\r\n", false, false},
	} {
		require.Equal(t, tc.offers, LiveSDPOffersVideo(tc.sdp), tc.name)
		require.Equal(t, tc.accepts, LiveSDPAcceptsVideo(tc.sdp), tc.name)
	}
}

// TestLiveTargetURLs checks provider URL construction, and that a malformed
// channel or identifier never produces a URL carrying the provider key elsewhere.
func TestLiveTargetURLs(t *testing.T) {
	t.Parallel()
	primary, err := LiveTarget{}.PrimaryURL()
	require.NoError(t, err)
	require.Equal(t, "wss://api.openai.com/v1/live/sessions", primary)
	proxy := LiveTarget{BaseURL: "http://live_proxy:8080/ignored?x=1"}
	attach, err := proxy.SessionWebSocketURL("live_1", "attach", url.Values{"graceful_close": {"false"}})
	require.NoError(t, err)
	require.Equal(t, "ws://live_proxy:8080/v1/live/sessions/live_1/attach?graceful_close=false", attach)
	override := LiveTarget{BaseURL: "https://ignored.test", Override: "https://edge.test/openai/v1/live/sessions/"}
	content, err := override.RESTURL("live_1", "content")
	require.NoError(t, err)
	require.Equal(t, "https://edge.test/openai/v1/live/sessions/live_1/content", content)
	sibling, err := override.SiblingRESTURL("responses", "resp_1")
	require.NoError(t, err)
	require.Equal(t, "https://edge.test/openai/v1/responses/resp_1", sibling)

	for _, base := range []string{"https://user:pw@api.openai.com", "ftp://api.openai.com", "https://a b.test", "https:///v1", "https://evil.test\\@api.openai.com"} {
		_, err := LiveTarget{BaseURL: base}.RESTURL()
		require.Error(t, err, base)
		require.NotContains(t, err.Error(), "pw")
	}
	for _, id := range []string{"", "../connections", "a/b", "a?b", "a%2fb", "a.b"} {
		_, err := LiveTarget{}.RESTURL(id)
		require.Error(t, err, id)
		_, err = LiveTarget{}.SessionWebSocketURL(id, "attach", nil)
		require.Error(t, err, id)
	}
}

// TestLiveModelFamily checks the model family predicate.
func TestLiveModelFamily(t *testing.T) {
	t.Parallel()
	require.True(t, IsLiveModel("gpt-live-1.2"))
	require.True(t, IsLiveModel(" GPT-LIVE-1 "))
	require.False(t, IsLiveModel("gpt-live-transcribe"))
	require.False(t, IsLiveModel("gpt-realtime-2.1"))
}
