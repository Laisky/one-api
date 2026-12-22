package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestDurationSpendGateAdmission checks the admission hold of a session billed by audio
// duration, which is two minutes at the billed price, and which sessions get a budget.
func TestDurationSpendGateAdmission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	for _, tc := range []struct {
		name, model, host string
		mode, api         int
		group             float64
		gate              bool
		initial           int64
		refusal           string
	}{
		{"translation", "gpt-realtime-translate", "api.openai.com", relaymode.RealtimeTranslation, apitype.OpenAI, 1, true, 34_000, ""},
		{"translation_group", "gpt-realtime-translate", "api.openai.com", relaymode.RealtimeTranslation, apitype.OpenAI, 2.5, true, 85_000, ""},
		{"translation_free_group", "gpt-realtime-translate", "api.openai.com", relaymode.RealtimeTranslation, apitype.OpenAI, 0, true, 0, ""},
		{"translation_in_the_eu", "gpt-realtime-translate", "eu.api.openai.com", relaymode.RealtimeTranslation, apitype.OpenAI, 1, true, 37_400, ""},
		{"whisper", "gpt-realtime-whisper", "api.openai.com", relaymode.Realtime, apitype.OpenAI, 1, true, 17_000, ""},
		{"conversation", "gpt-realtime", "api.openai.com", relaymode.Realtime, apitype.OpenAI, 1, false, 0, ""},
		{"translation_without_price", "gpt-realtime", "api.openai.com", relaymode.RealtimeTranslation, apitype.OpenAI, 1, false, 0, "no price per second"},
		{"translation_elsewhere", "gpt-realtime-translate", "example.com", relaymode.RealtimeTranslation, apitype.Gemini, 1, false, 0, "does not serve Realtime translation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
			m := realtimeResidencyMeta(tc.model, tc.host)
			m.Mode, m.APIType = tc.mode, tc.api
			gate, refused := newDurationSpendGate(c, m, realtimeSettlementPricing(m, provider, quota.ComputeInput{GroupRatio: tc.group,
				ModelRatio: pricing.ResolveModelRatioAt(tc.model, nil, nil, provider, m.StartTime)}))
			if tc.refusal != "" {
				require.Nil(t, gate)
				require.Equal(t, http.StatusBadRequest, refused.StatusCode)
				require.Contains(t, refused.Message, tc.refusal)
				require.True(t, isLocalDispatchRefusal(refused.RawError), "another channel may serve the session")
				return
			}
			require.Nil(t, refused)
			require.Equal(t, tc.gate, gate != nil)
			if gate != nil {
				require.Equal(t, tc.initial, gate.initial)
				require.True(t, gate.PricesDuration("gpt-realtime-whisper"))
				require.False(t, gate.PricesDuration("gpt-realtime"))
				require.False(t, gate.PricesDuration("unknown-model"))
			}
		})
	}
}
