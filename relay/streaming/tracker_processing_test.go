package streaming

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestQuotaTrackerChargesProcessingRates checks that the interim charge of a
// running stream uses the requested processing tier and the channel's regional
// surcharge, and that a reported tier replaces the requested one. Charging the
// standard price until the final receipt would let a stream outspend its funds.
// Parameter t reports failures.
func TestQuotaTrackerChargesProcessingRates(t *testing.T) {
	t.Parallel()
	const reserved = 500
	configs := map[string]model.ModelConfigLocal{"tiered": {Ratio: 2, CompletionRatio: 4,
		ServiceTiers: map[string]model.ServiceTierPricingLocal{"fast": {Multiplier: 3}, "flex": {Multiplier: 0.5}}}}
	const standard = 1000*2 + 100*2*4
	for _, tc := range []struct {
		name, requested, reported string
		residency                 float64
		want                      int64
	}{
		{"standard", "", "", 1, standard},
		{"fast", "fast", "", 1, 3 * standard},
		{"priority names the same tier", "priority", "", 1, 3 * standard},
		{"flex", "flex", "", 1, standard / 2},
		{"unreported auto pays the highest tier", "auto", "", 1, 3 * standard},
		{"regional", "", "", 1.1, 3080},
		{"fast and regional", "fast", "", 1.1, 9240},
		{"downgraded by the provider", "fast", "default", 1, standard},
	} {
		tracker := NewQuotaTracker(QuotaTrackerParams{ModelName: "tiered", ModelRatio: 2, GroupRatio: 1, PromptTokens: 1000,
			PreConsumedQuota: reserved, ChannelModelConfigs: configs, ServiceTier: tc.requested, ResidencyMultiplier: tc.residency})
		tracker.completionSum = 100
		if tc.reported != "" {
			tracker.finalUsage = &relaymodel.Usage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100, ServiceTier: tc.reported}
		}
		require.Equal(t, tc.want-reserved, tracker.computeTargetQuotaLocked(), tc.name)
	}
}
