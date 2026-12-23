package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// TestLiveBackendAdmissionTokenAllowList checks that the model a session delegates to
// must be on the token's allow-list, both when the session starts and in every later
// update, and that a refused document is never forwarded.
func TestLiveBackendAdmissionTokenAllowList(t *testing.T) {
	startFrame := []byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`)
	updateFrame := []byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`)
	for models, allowed := range map[string]bool{"": true, "gpt-live-1.2,gpt-6-sol": true, "gpt-live-1.2": false} {
		t.Run(models, func(t *testing.T) {
			admission := &liveAdmission{ctx: context.Background(), meta: &meta.Meta{ChannelType: channeltype.OpenAI}, allowedModels: models,
				pricing: quotautil.ComputeInput{PricingAdaptor: &openai.Adaptor{ChannelType: channeltype.OpenAI}}}
			start, err := openai.ParseLiveSessionStart(startFrame)
			require.NoError(t, err)
			starting, updating := admission.policy(), admission.policy()
			payload, startErr := start.Admit("gpt-live-1.2", starting)
			event, updateErr := updating.FilterClientEvent(updateFrame)
			if allowed {
				require.NoError(t, startErr)
				require.NotEmpty(t, payload)
				require.NoError(t, updateErr)
				require.NotEmpty(t, event.Frame)
				require.Equal(t, "gpt-6-sol", updating.Backend().Model)
				return
			}
			require.ErrorContains(t, startErr, "does not have permission")
			require.Empty(t, payload)
			require.ErrorContains(t, updateErr, "does not have permission")
			require.Empty(t, event.Frame)
			require.Empty(t, updating.Backend().Model)
		})
	}
}
