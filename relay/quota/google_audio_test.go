package quota

import (
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/model"
)

// TestReview607NativeAudioSurcharge qualifies measured native Google audio pricing
// through settlement. A receipt whose cache split or audio count is unusable pays
// the dearest price it allows and says so.
func TestReview607NativeAudioSurcharge(t *testing.T) {
	const scale = 1000
	for _, tc := range []struct {
		name    string
		receipt *model.NativeGoogleAudioUsage
		cached  int
		want    float64
		reason  string
	}{
		{"text-unchanged", nil, 0, 0, ""},
		{"audio", &model.NativeGoogleAudioUsage{Tokens: 80 * scale, CachedKnown: true}, 0, 160, ""},
		{"cached-audio", &model.NativeGoogleAudioUsage{Tokens: 80 * scale, CachedTokens: 20 * scale, CachedKnown: true}, 30, 124, ""},
		{"missing-cache-details", &model.NativeGoogleAudioUsage{Tokens: 80 * scale}, 30, 142, audioCacheSplitReason},
		{"invalid", &model.NativeGoogleAudioUsage{Tokens: 101 * scale, CachedKnown: true}, 0, 200, audioUnattributedReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := &model.Usage{PromptTokens: 100 * scale, NativeGoogleAudio: tc.receipt,
				PromptTokensDetails: &model.UsagePromptTokensDetails{CachedTokens: tc.cached * scale}}
			result := Compute(ComputeInput{Usage: usage, ModelName: "native-audio", ModelRatio: 1, GroupRatio: 1,
				ChannelModelConfigs: map[string]modelcfg.ModelConfigLocal{"native-audio": {
					Ratio: 1, CachedInputRatio: 0.1, Audio: &modelcfg.AudioPricingLocal{PromptRatio: 3}}}})
			text := float64(100-tc.cached) + 0.1*float64(tc.cached)
			require.InDelta(t, (text+tc.want)*scale, float64(result.TotalQuota), 1)
			require.Equal(t, tc.reason, result.UpperBoundReason)
			require.False(t, result.UnpricedUsage, "a labelled charge replaces an unpriced receipt")
		})
	}
}
