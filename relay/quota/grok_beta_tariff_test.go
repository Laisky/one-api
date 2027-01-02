package quota_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/xai"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// TestGrokBetaReceiptTier proves full-request billing at the inclusive prompt
// cutoff, including cached input and output, through the actual quota engine.
func TestGrokBetaReceiptTier(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		prompt    int
		shortRate float64
	}{
		{255_999, 1}, {256_000, 2},
	} {
		const cached, output = 1000, 100
		input := quotautil.ComputeInput{
			ModelName: adaptor.XAIGrok5BetaModel, ModelRatio: billingratio.MilliTokensUsd, GroupRatio: 1,
			PricingAdaptor: &xai.Adaptor{}, RequestTime: time.Now().UTC(),
			Usage: &relaymodel.Usage{PromptTokens: tc.prompt, CompletionTokens: output, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: cached}},
		}
		want := int64(math.Ceil((float64(tc.prompt-cached)*tc.shortRate + cached*.1*tc.shortRate + output*3*tc.shortRate) * billingratio.MilliTokensUsd))
		got := quotautil.Compute(input)
		require.Equal(t, want, got.TotalQuota)
		require.Equal(t, cached, got.CachedPromptTokens)
		input.Usage = &relaymodel.Usage{PromptTokens: tc.prompt}
		quote, applies, err := quotautil.EstimateTierAdmission(input, output, 0, quotautil.AdmissionOptions{})
		require.NoError(t, err)
		require.True(t, applies)
		require.Equal(t, int64(math.Ceil((float64(tc.prompt)*tc.shortRate+output*3*tc.shortRate)*billingratio.MilliTokensUsd)), quote)
		require.GreaterOrEqual(t, quote, got.TotalQuota)
	}
}
