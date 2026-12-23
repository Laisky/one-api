package quota

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestResolveProcessingRates checks which evidence selects the price modifiers and
// that unpriced or unreported processing is never charged as standard.
func TestResolveProcessingRates(t *testing.T) {
	t.Parallel()
	tiered := adaptor.ModelConfig{ServiceTiers: map[string]adaptor.ServiceTierPricing{"priority": {Multiplier: 2}, "flex": {Multiplier: 0.5}}}
	claude := adaptor.ModelConfig{ServiceTiers: map[string]adaptor.ServiceTierPricing{adaptor.InferenceSpeedFast: {Multiplier: 2}},
		GeoMultipliers: map[string]float64{"us": 1.1}}
	for _, tc := range []struct {
		name     string
		cfg      adaptor.ModelConfig
		input    ComputeInput
		usage    relaymodel.Usage
		want     float64
		unpriced bool
	}{
		{name: "standard", cfg: tiered, want: 1},
		{name: "requested tier funds admission", cfg: tiered, input: ComputeInput{ServiceTier: "fast"}, want: 2},
		{name: "reported downgrade wins", cfg: tiered, input: ComputeInput{ServiceTier: "priority"}, usage: relaymodel.Usage{ServiceTier: "default"}, want: 1},
		{name: "reported upgrade wins", cfg: tiered, input: ComputeInput{ServiceTier: "flex"}, usage: relaymodel.Usage{ServiceTier: "priority"}, want: 2},
		{name: "auto without a report", cfg: tiered, input: ComputeInput{ServiceTier: "auto"}, want: 2},
		{name: "lost report of a discounted request", cfg: tiered, input: ComputeInput{ServiceTier: "flex"}, usage: relaymodel.Usage{ServiceTierUnverified: true}, want: 2},
		{name: "unknown tier", cfg: tiered, usage: relaymodel.Usage{ServiceTier: "scale"}, want: 2, unpriced: true},
		{name: "tier without a tariff", cfg: adaptor.ModelConfig{}, usage: relaymodel.Usage{ServiceTier: "on_demand"}, want: 1},
		{name: "capacity commitment is not a price", cfg: claude, input: ComputeInput{ModelName: "claude-opus-5-6"}, usage: relaymodel.Usage{ServiceTier: "priority"}, want: 1},
		{name: "fast speed", cfg: claude, usage: relaymodel.Usage{Speed: "fast"}, want: 2},
		{name: "fast speed in a priced location", cfg: claude, usage: relaymodel.Usage{Speed: "fast", InferenceGeo: "US"}, want: 2.2},
		{name: "unsurcharged location", cfg: claude, usage: relaymodel.Usage{InferenceGeo: "global"}, want: 1},
		{name: "unlisted fast speed", cfg: adaptor.ModelConfig{}, usage: relaymodel.Usage{Speed: "fast"}, want: 2, unpriced: true},
	} {
		tc.input.Usage, tc.input.RequestTime = &tc.usage, time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
		rates, err := resolveProcessingRates(tc.input, tc.cfg)
		require.InDelta(t, tc.want, rates.Token, 1e-12, tc.name)
		require.InDelta(t, tc.want, rates.CachedInput, 1e-12, tc.name)
		require.Equal(t, tc.unpriced, err != nil, tc.name)
	}
}

// TestComputeAppliesProcessingRates checks the final charge: every token category
// of a long-context receipt is scaled, for catalog prices and for a channel's flat
// ratio override.
func TestComputeAppliesProcessingRates(t *testing.T) {
	t.Parallel()
	usage := func(tier string) *relaymodel.Usage {
		return &relaymodel.Usage{PromptTokens: 1000, CompletionTokens: 100, ServiceTier: tier, CacheWrite5mTokens: 300,
			PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: 200}, PromptCache: relaymodel.PromptCacheIncluded}
	}
	configs := map[string]model.ModelConfigLocal{"tiered-model": {Ratio: 1, CompletionRatio: 5, CachedInputRatio: 0.1, CacheWrite5mRatio: 1.25,
		Tiers: []model.ModelRatioTierLocal{{Ratio: 2, CompletionRatio: 3.75, CachedInputRatio: 0.2, CacheWrite5mRatio: 2.5, InputTokenThreshold: 900}}}}
	base := ComputeInput{ModelName: "tiered-model", ModelRatio: 1, GroupRatio: 1, ChannelModelConfigs: configs, Usage: usage("")}
	// 500*2 + 200*0.2 + 300*2.5 + 100*7.5 = 2,540.
	require.Equal(t, int64(2_540), Compute(base).TotalQuota)
	scaled := base
	scaled.ResidencyMultiplier = 1.1
	require.Equal(t, int64(2_794), Compute(scaled).TotalQuota)
	flat := scaled
	flat.ChannelModelRatio = map[string]float64{"tiered-model": 4}
	unscaled := flat
	unscaled.ResidencyMultiplier = 0
	require.InDelta(t, float64(Compute(unscaled).TotalQuota)*1.1, float64(Compute(flat).TotalQuota), 1)
}
