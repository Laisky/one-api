package controller

import (
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestLiveBackendAdmissionTokenAllowList(t *testing.T) {
	pricing := quotautil.ComputeInput{PricingAdaptor: &openai.Adaptor{ChannelType: channeltype.OpenAI}}
	startFrame := []byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`)
	updateFrame := []byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`)
	for _, tc := range []struct {
		models  string
		allowed bool
	}{
		{"", true}, {"gpt-live-1.2,gpt-6-sol", true}, {"gpt-live-1.2", false},
	} {
		t.Run(tc.models, func(t *testing.T) {
			admit := liveBackendAdmission(pricing, tc.models)
			start, err := openai.ParseLiveSessionStart(startFrame)
			require.NoError(t, err)
			payload, err := start.Admit("gpt-live-1.2", admit)
			if tc.allowed {
				require.NoError(t, err)
				require.NotEmpty(t, payload)
			} else {
				require.ErrorContains(t, err, "does not have permission")
				require.Empty(t, payload)
			}
			payload, backend, err := openai.FilterLiveClientEvent(updateFrame, admit)
			if tc.allowed {
				require.NoError(t, err)
				require.Equal(t, "gpt-6-sol", backend)
				require.NotEmpty(t, payload)
			} else {
				require.ErrorContains(t, err, "does not have permission")
				require.Empty(t, payload)
				require.Empty(t, backend)
			}
		})
	}
}
