package openai

import (
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// startedLivePolicy returns the policy of a session that delegates to gpt-6-sol with the
// caller's own limit of 512 output tokens. Parameters: t fails on error and policy admits
// the settings. Returns: the policy.
func startedLivePolicy(t *testing.T, policy *LiveSessionPolicy) *LiveSessionPolicy {
	t.Helper()
	start, err := ParseLiveSessionStart([]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`))
	require.NoError(t, err)
	_, err = start.Admit("gpt-live-1.2", policy)
	require.NoError(t, err)
	return policy
}

// backendUpdate renders a session.update of delegated settings.
func backendUpdate(responses string) []byte {
	return []byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":` + responses + `}}}`)
}

// backendUpdated renders the provider's statement of delegated settings.
func backendUpdated(responses string) []byte {
	return []byte(`{"type":"session.updated","session":{"delegation":{"type":"responses","responses":` + responses + `}}}`)
}

// TestReviewLiveAmbiguousEvent checks that an event whose type can be read in two ways is
// refused.
func TestReviewLiveAmbiguousEvent(t *testing.T) {
	t.Parallel()
	for _, frame := range []string{
		`{"type":"decision.create","Type":"session.input_audio.append","decision":{}}`,
		`{"Type":"session.input_audio.append","audio":"AAAA"}`,
	} {
		_, err := testLivePolicy(nil).FilterClientEvent([]byte(frame))
		require.Error(t, err, frame)
	}
}

// TestReviewLiveSparseDelegation checks that a sparse update gains neither a model nor a
// limit on its way to the provider.
func TestReviewLiveSparseDelegation(t *testing.T) {
	t.Parallel()
	event, err := startedLivePolicy(t, testLivePolicy(nil)).FilterClientEvent(backendUpdate(`{"instructions":"short"}`))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"instructions": "short", "service_tier": "default"}, sentLiveSettings(t, event.Frame))
}

// TestReviewLiveOmittedLimit checks that a new model keeps the limit the caller chose.
func TestReviewLiveOmittedLimit(t *testing.T) {
	t.Parallel()
	policy := startedLivePolicy(t, testLivePolicy(nil))
	event, err := policy.FilterClientEvent(backendUpdate(`{"model":"gpt-6-luna"}`))
	require.NoError(t, err)
	require.NotContains(t, sentLiveSettings(t, event.Frame), "max_output_tokens")
	require.Equal(t, realtime.OpenAILiveCall{Model: "gpt-6-luna", MaxOutput: 512, ServiceTier: "default"}, policy.Backend())
}

// TestReviewLivePolicyUsesAcknowledgedSettings checks that a sparse update is judged with
// the settings that the provider confirmed, and with those it may still confirm, so that a
// refused or pending change can hide nothing.
func TestReviewLivePolicyUsesAcknowledgedSettings(t *testing.T) {
	t.Parallel()
	// Web searches are billable with gpt-6-luna only.
	newPolicy := func() *LiveSessionPolicy {
		return startedLivePolicy(t, NewLiveSessionPolicy(func(request LiveBackendRequest) (LiveBackendGrant, error) {
			if len(request.Tools) > 0 && request.Model != "gpt-6-luna" {
				return LiveBackendGrant{}, errors.New("no price")
			}
			return LiveBackendGrant{Model: request.Model, MaxOutputTokens: 2048}, nil
		}, nil))
	}
	const search = `{"tools":[{"type":"web_search"}]}`
	luna := `{"model":"gpt-6-luna","max_output_tokens":1024}`

	policy := newPolicy()
	_, err := policy.FilterClientEvent(backendUpdate(luna))
	require.NoError(t, err)
	_, err = policy.FilterClientEvent(backendUpdate(search))
	requireLiveRefusal(t, err, "unsupported_live_control")
	policy.Acknowledge([]byte(`{"type":"error","error":{"code":"invalid_request_error"}}`))
	_, err = policy.FilterClientEvent(backendUpdate(search))
	requireLiveRefusal(t, err, "unsupported_live_control")
	// The next statement of the session shows that gpt-6-sol has stayed in force.
	_, err = policy.FilterClientEvent(backendUpdate(`{"instructions":"still old"}`))
	require.NoError(t, err)
	policy.Acknowledge(backendUpdated(`{"model":"gpt-6-sol","max_output_tokens":512}`))
	require.Equal(t, realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 512, ServiceTier: "default"}, policy.Backend())

	// Once the provider has confirmed the new model, only that one counts.
	policy = newPolicy()
	_, err = policy.FilterClientEvent(backendUpdate(luna))
	require.NoError(t, err)
	policy.Acknowledge([]byte(`{"type":"error","error":{"code":"invalid_audio"}}`))
	policy.Acknowledge(backendUpdated(luna))
	event, err := policy.FilterClientEvent(backendUpdate(search))
	require.NoError(t, err)
	require.NotContains(t, sentLiveSettings(t, event.Frame), "max_output_tokens")
	require.EqualValues(t, 1024, policy.Backend().MaxOutput)
	// Its searches are judged together with a later model.
	policy.Acknowledge(backendUpdated(`{"model":"gpt-6-luna-2026-10-01","max_output_tokens":1024,"tools":[{"type":"web_search"}]}`))
	_, err = policy.FilterClientEvent(backendUpdate(`{"model":"gpt-6-sol"}`))
	requireLiveRefusal(t, err, "unsupported_live_control")
}

// TestLiveAcknowledgedDefaults checks which limit a session has while the provider has not
// confirmed one, and after it has stated another one than was sent.
func TestLiveAcknowledgedDefaults(t *testing.T) {
	t.Parallel()
	policy := testLivePolicy(nil)
	first, err := policy.FilterClientEvent(backendUpdate(`{"model":"gpt-6-sol","max_output_tokens":512}`))
	require.NoError(t, err)
	require.EqualValues(t, 512, sentLiveSettings(t, first.Frame)["max_output_tokens"])
	// If the provider refuses the first update, this one starts the delegation.
	second, err := policy.FilterClientEvent(backendUpdate(`{"model":"gpt-6-luna"}`))
	require.NoError(t, err)
	require.EqualValues(t, 512, sentLiveSettings(t, second.Frame)["max_output_tokens"], "an unconfirmed limit is stated again")
	policy.Acknowledge(backendUpdated(`{"model":"gpt-6-sol","max_output_tokens":512}`))
	policy.Acknowledge(backendUpdated(`{"model":"gpt-6-luna","max_output_tokens":300}`))
	require.Equal(t, realtime.OpenAILiveCall{Model: "gpt-6-luna", MaxOutput: 300, ServiceTier: "default"}, policy.Backend())
	for _, frame := range []string{`{"type":"session.updated"}`, `{"type":"session.updated","session":{"delegation":{"type":"responses"}}}`,
		`{"type":"session.updated","session":7}`, `{"type":"session.output_audio.delta","audio":"session.updated"}`} {
		policy.Acknowledge([]byte(frame))
		require.Equal(t, "gpt-6-luna", policy.Backend().Model, frame)
	}
	policy.Acknowledge([]byte(`{"type":"session.updated","session":{"delegation":{"type":"client"}}}`))
	require.Empty(t, policy.Backend().Model)
}
