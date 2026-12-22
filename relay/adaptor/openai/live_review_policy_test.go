package openai

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestReviewLiveAmbiguousEvent(t *testing.T) {
	for _, s := range []string{
		`{"type":"decision.create","Type":"session.input_audio.append","decision":{}}`,
		`{"Type":"session.input_audio.append","audio":"AAAA"}`,
	} {
		_, _, err := FilterLiveClientEvent([]byte(s), allowBackend)
		require.Error(t, err)
	}
}
func TestReviewLiveSparseDelegation(t *testing.T) {
	p := newLiveClientPolicy([]byte(`{"type":"session.start","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`))
	frame, _, err := p.filter([]byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"instructions":"short"}}}}`), allowBackend)
	require.NotContains(t, string(frame), `"model"`)
	require.NotContains(t, string(frame), `"max_output_tokens"`)
	require.NoError(t, err)
}
func TestReviewLiveOmittedLimit(t *testing.T) {
	p := newLiveClientPolicy([]byte(`{"type":"session.start","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`))
	frame, _, err := p.filter([]byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-luna"}}}}`), allowBackend)
	require.NoError(t, err)
	_, exists := LiveDelegatedOutputLimit(frame)
	require.False(t, exists)
}

func TestReviewLivePolicyUsesAcknowledgedSettings(t *testing.T) {
	p := newLiveClientPolicy([]byte(`{"type":"session.start","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`))
	_, _, err := p.filter([]byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-luna","max_output_tokens":1024}}}}`), allowBackend)
	require.NoError(t, err)
	require.Equal(t, "gpt-6-sol", p.model)
	require.EqualValues(t, 512, p.maxOutput)
	p.observeSessionFrame([]byte(`{"type":"error","error":{"code":"invalid_request_error"}}`))
	_, model, err := p.filter([]byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"instructions":"still old"}}}}`), allowBackend)
	require.NoError(t, err)
	require.Equal(t, "gpt-6-sol", model)
	p.observeSessionFrame([]byte(`{"type":"session.updated","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-luna","max_output_tokens":1024}}}}`))
	frame, model, err := p.filter([]byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"instructions":"new"}}}}`), allowBackend)
	require.NoError(t, err)
	require.Equal(t, "gpt-6-luna", model)
	require.NotContains(t, string(frame), "max_output_tokens")
	require.EqualValues(t, 1024, p.maxOutput)
}
