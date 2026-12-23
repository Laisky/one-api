package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// liveSource is a session created as "alias" with a priority backend limited to 700
// output tokens.
var liveSource = LiveInheritance{ClientModel: "alias", UpstreamModel: "gpt-live-1.2", ClientBackend: "alias-gpt-6-sol",
	Backend: realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 700, ServiceTier: "priority"}}

// TestLiveForkAdmit checks that a fork states the inherited backend settings, applies
// the caller's overrides on top and funds exactly what it sends.
func TestLiveForkAdmit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, session string
		sent          string
		backend       realtime.OpenAILiveCall
	}{
		{"nothing changed", ``, `{"model":"gpt-6-sol","max_output_tokens":700,"service_tier":"priority"}`,
			realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 700, ServiceTier: "priority"}},
		{"null session", `"session":null`, `{"model":"gpt-6-sol","max_output_tokens":700,"service_tier":"priority"}`,
			realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 700, ServiceTier: "priority"}},
		{"instructions only", `"session":{"delegation":{"responses":{"instructions":"Be brief."}}}`,
			`{"model":"gpt-6-sol","max_output_tokens":700,"service_tier":"priority","instructions":"Be brief."}`,
			realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 700, ServiceTier: "priority"}},
		{"new model gets its own limit", `"session":{"delegation":{"type":"responses","responses":{"model":"alias-gpt-6-terra","service_tier":"default"}}}`,
			`{"model":"gpt-6-terra","max_output_tokens":2048,"service_tier":"default"}`,
			realtime.OpenAILiveCall{Model: "gpt-6-terra", MaxOutput: 2048, ServiceTier: "default"}},
		{"explicit limit", `"session":{"delegation":{"responses":{"max_output_tokens":64}}}`,
			`{"model":"gpt-6-sol","max_output_tokens":64,"service_tier":"priority"}`,
			realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 64, ServiceTier: "priority"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := tc.session
			if member != "" {
				member = "," + member
			}
			fork, err := ParseLiveForkStart([]byte(`{"type":"session.start"` + member + `}`))
			require.NoError(t, err)
			policy := testLivePolicy(nil)
			policy.Inherit(liveSource)
			frame, err := fork.Admit(policy)
			require.NoError(t, err)
			settings, err := json.Marshal(sentLiveSettings(t, frame))
			require.NoError(t, err)
			require.JSONEq(t, tc.sent, string(settings))
			require.NotContains(t, string(frame), "gpt-live", "the provider keeps the source's model")
			require.Equal(t, tc.backend, policy.Backend())
		})
	}
}

// TestLiveForkWithoutInheritedBackend checks a source that had no delegated backend:
// nothing is invented, and an override must be complete.
func TestLiveForkWithoutInheritedBackend(t *testing.T) {
	t.Parallel()
	source := LiveInheritance{ClientModel: "alias", UpstreamModel: "gpt-live-1.2"}
	admit := func(frame string) (string, *LiveSessionPolicy, error) {
		fork, err := ParseLiveForkStart([]byte(frame))
		require.NoError(t, err)
		policy := testLivePolicy(nil)
		policy.Inherit(source)
		sent, err := fork.Admit(policy)
		return string(sent), policy, err
	}
	sent, policy, err := admit(`{"type":"session.start"}`)
	require.NoError(t, err)
	require.NotContains(t, sent, "delegation")
	require.Empty(t, policy.Backend().Model)
	_, _, err = admit(`{"type":"session.start","session":{"delegation":{"responses":{"instructions":"x"}}}}`)
	requireLiveRefusal(t, err, "invalid_delegation")
	_, policy, err = admit(`{"type":"session.start","session":{"delegation":{"responses":{"model":"gpt-6-sol"}}}}`)
	require.NoError(t, err)
	require.Equal(t, realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 2048, ServiceTier: "default"}, policy.Backend())
}

// TestLiveBackendConfigurationSize checks the size that a hidden backend warm-up is charged
// for: everything that the provider receives, and for a fork also what it inherits.
func TestLiveBackendConfigurationSize(t *testing.T) {
	t.Parallel()
	size := func(frame []byte) int64 {
		var sent struct {
			Session struct {
				Delegation struct {
					Responses json.RawMessage `json:"responses"`
				} `json:"delegation"`
			} `json:"session"`
		}
		require.NoError(t, json.Unmarshal(frame, &sent))
		return realtime.LiveConfigurationTokens(sent.Session.Delegation.Responses)
	}
	instructions := strings.Repeat("Be brief. ", 500)
	start, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"alias","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","instructions":"` + instructions + `","tools":[{"type":"web_search"}]}}}}`))
	require.NoError(t, err)
	policy := testLivePolicy(nil)
	frame, err := start.Admit("gpt-live-1.2", policy)
	require.NoError(t, err)
	require.Greater(t, policy.Configuration(), int64(6_000), "instructions and the hosted tool count")
	require.Equal(t, size(frame), policy.Configuration())

	inherited := liveSource
	inherited.Configuration = policy.Configuration()
	for _, override := range []string{`{}`, `{"delegation":{"responses":{"instructions":"` + instructions + `"}}}`} {
		fork, err := ParseLiveForkStart([]byte(`{"type":"session.start","session":` + override + `}`))
		require.NoError(t, err)
		forked := testLivePolicy(nil)
		forked.Inherit(inherited)
		frame, err := fork.Admit(forked)
		require.NoError(t, err)
		require.Equal(t, policy.Configuration()+size(frame), forked.Configuration())
	}

	client, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"alias","delegation":{"type":"client"}}}`))
	require.NoError(t, err)
	policy = testLivePolicy(nil)
	_, err = client.Admit("gpt-live-1.2", policy)
	require.NoError(t, err)
	require.Zero(t, policy.Configuration())
}

// TestLiveForkRefusals covers forks the gateway cannot bill or that would change the
// source's model.
func TestLiveForkRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, frame, code string }{
		{"not a start", `{"type":"session.update"}`, "invalid_first_event"},
		{"model", `{"type":"session.start","session":{"model":"gpt-live-1"}}`, "invalid_model"},
		{"disguised model", `{"type":"session.start","session":{"Model":"gpt-live-1","model":"gpt-live-1"}}`, "ambiguous_parameter"},
		{"client delegation", `{"type":"session.start","session":{"delegation":{"type":"client"}}}`, "invalid_delegation"},
		{"unpriced backend", `{"type":"session.start","session":{"delegation":{"responses":{"model":"unpriced"}}}}`, "unsupported_live_control"},
		{"unpriced tier", `{"type":"session.start","session":{"delegation":{"responses":{"service_tier":"scale"}}}}`, "unsupported_live_control"},
		{"unpriced tool", `{"type":"session.start","session":{"delegation":{"responses":{"tools":[{"type":"mcp"}]}}}}`, "unsupported_live_control"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fork, err := ParseLiveForkStart([]byte(tc.frame))
			if err == nil {
				policy := testLivePolicy(nil)
				policy.Inherit(liveSource)
				_, err = fork.Admit(policy)
			}
			requireLiveRefusal(t, err, tc.code)
		})
	}
	_, err := ParseLiveForkBody([]byte(`{"transport":{"type":"sip"}}`))
	requireLiveRefusal(t, err, "unsupported_live_transport")
	_, err = ParseLiveForkBody([]byte(`{}`))
	require.Error(t, err)
}

// TestLiveForkBodyLocksBrowser checks that a WebRTC fork locks the untrusted data
// channel like a new session, and reports offered video.
func TestLiveForkBodyLocksBrowser(t *testing.T) {
	t.Parallel()
	fork, err := ParseLiveForkBody([]byte(`{"transport":{"type":"webrtc","sdp":"v=0\r\nm=video 9 X 102\r\n"}}`))
	require.NoError(t, err)
	require.True(t, fork.OfferHasVideo)
	policy := testLivePolicy(nil)
	policy.Inherit(liveSource)
	body, err := fork.Admit(policy)
	require.NoError(t, err)
	require.Contains(t, string(body), `"allowed_client_events"`)
	require.NotContains(t, string(body), "session.update")
	require.Contains(t, string(body), `m=video 9 X 102`)
}

// TestLiveInheritedUpdate checks that a sideband's sparse update is judged with the
// settings the running session already has.
func TestLiveInheritedUpdate(t *testing.T) {
	t.Parallel()
	var seen []LiveBackendRequest
	policy := testLivePolicy(&seen)
	policy.Inherit(liveSource)
	event, err := policy.FilterClientEvent([]byte(`{"type":"session.update","session":{"model":"alias","delegation":{"responses":{"instructions":"x"}}}}`))
	require.NoError(t, err)
	require.Equal(t, []LiveBackendRequest{{Model: "alias-gpt-6-sol", ServiceTier: "priority"}}, seen)
	settings := sentLiveSettings(t, event.Frame)
	require.Equal(t, "priority", settings["service_tier"])
	require.NotContains(t, settings, "max_output_tokens", "the limit in force stays")
	require.Contains(t, string(event.Frame), `"model":"gpt-live-1.2"`)
	require.Equal(t, liveSource.Backend, policy.Backend())
}

// TestLiveCallRequests checks SIP creation and acceptance: settings pass the same
// policy, call details pass unchanged, and no browser rules are added.
func TestLiveCallRequests(t *testing.T) {
	t.Parallel()
	const trunk = `{"type":"sip","destination":"+15550100","trunk":{"provider_url":"sips:sip.example.com"}}`
	created, err := ParseLiveCreateRequest([]byte(`{"session":{"model":"alias","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}},"transport":` + trunk + `}`))
	require.NoError(t, err)
	require.Equal(t, "sip", created.Transport)
	require.False(t, created.OfferHasVideo)
	policy := testLivePolicy(nil)
	body, err := created.Admit("gpt-live-1.2", policy)
	require.NoError(t, err)
	var sent struct {
		Transport json.RawMessage `json:"transport"`
	}
	require.NoError(t, json.Unmarshal(body, &sent))
	require.JSONEq(t, trunk, string(sent.Transport))
	require.NotContains(t, string(body), "allowed_client_events")
	require.EqualValues(t, 2048, sentLiveSettings(t, body)["max_output_tokens"])
	require.Equal(t, realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 2048, ServiceTier: "default"}, policy.Backend())

	accepted, err := ParseLiveAcceptRequest([]byte(`{"session":{"type":"live","model":"alias"}}`))
	require.NoError(t, err)
	require.Equal(t, "alias", accepted.Start.Model)
	body, err = accepted.Admit("gpt-live-1.2", testLivePolicy(nil))
	require.NoError(t, err)
	require.JSONEq(t, `{"session":{"type":"live","model":"gpt-live-1.2"}}`, string(body))
	_, err = ParseLiveAcceptRequest([]byte(`{"session":{"type":"live"}}`))
	requireLiveRefusal(t, err, "invalid_model")
}

// TestLiveAttachURL checks that a sideband leaves the session running unless the
// caller asks otherwise, and that caller values cannot change the provider path.
func TestLiveAttachURL(t *testing.T) {
	t.Parallel()
	target := LiveTarget{BaseURL: "https://api.openai.com", APIKey: "k"}
	for value, query := range map[string]string{"": "graceful_close=false", "false": "graceful_close=false", "true": "graceful_close=true"} {
		dialURL, err := LiveAttachURL(target, "live_1", value)
		require.NoError(t, err)
		require.Equal(t, "wss://api.openai.com/v1/live/sessions/live_1/attach?"+query, dialURL)
	}
	_, err := LiveAttachURL(target, "live_1", "true&model=x")
	requireLiveRefusal(t, err, "invalid_request_error")
	_, err = LiveAttachURL(target, "../files", "")
	require.Error(t, err)
	_, err = LiveAttachURL(target, strings.Repeat("a", 300), "")
	require.Error(t, err)
}
