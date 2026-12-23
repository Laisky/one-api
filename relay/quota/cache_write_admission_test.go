package quota_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// TestFlatAdmissionCacheWriteRate proves a flat quote reserves the costliest
// cache write a request permits under the tariff that settles it, so the hold of
// a request with cache controls covers a prompt that is written completely.
func TestFlatAdmissionCacheWriteRate(t *testing.T) {
	const name = "claude-opus-5-6"
	provider := &anthropic.Adaptor{}
	published := provider.GetModelRatio(name)
	require.Positive(t, published)
	for label, tc := range map[string]struct {
		group            float64
		configs          map[string]modelcfg.ModelConfigLocal
		write5m, write1h bool
		want             float64
	}{
		"no_control":       {group: 1, want: published},
		"5m":               {group: 1, write5m: true, want: 1.25 * published},
		"1h":               {group: 1, write1h: true, want: 2 * published},
		"both":             {group: 1, write5m: true, write1h: true, want: 2 * published},
		"group":            {group: 3, write5m: true, want: 3 * 1.25 * published},
		"group_1h":         {group: 3, write1h: true, want: 3 * 2 * published},
		"free_group":       {group: 0, write1h: true, want: 0},
		"channel_override": {group: 1, write1h: true, configs: map[string]modelcfg.ModelConfigLocal{name: {Ratio: 5 * published}}, want: 10 * published},
		"channel_writes":   {group: 1, write5m: true, configs: map[string]modelcfg.ModelConfigLocal{name: {Ratio: published, CacheWrite5mRatio: 7 * published}}, want: 7 * published},
		"free_writes":      {group: 1, write5m: true, configs: map[string]modelcfg.ModelConfigLocal{name: {Ratio: published, CacheWrite5mRatio: -1}}, want: published},
	} {
		ratio := published
		if config, ok := tc.configs[name]; ok {
			ratio = config.Ratio
		}
		input := quota.ComputeInput{Usage: &relaymodel.Usage{PromptTokens: 10_000}, ModelName: name, ModelRatio: ratio, GroupRatio: tc.group,
			ChannelModelConfigs: tc.configs, PricingAdaptor: provider,
			ServiceTier: "priority", ResidencyMultiplier: 1.1}
		rate := quota.FlatAdmissionCacheWriteRate(input, ratio*tc.group, tc.write5m, tc.write1h)
		require.InDelta(t, tc.want, rate, 1e-9, label)

		// The standard-rate quote covers a receipt whose prompt is all writes.
		written := &relaymodel.Usage{PromptCache: relaymodel.PromptCacheExcluded}
		if tc.write1h {
			written.CacheWrite1hTokens = 10_000
		} else if tc.write5m {
			written.CacheWrite5mTokens = 10_000
		}
		settled := input
		settled.Usage, settled.ServiceTier, settled.ResidencyMultiplier = written, "", 0
		require.GreaterOrEqual(t, rate*10_000+1, float64(quota.Compute(settled).TotalQuota), label)
	}
	require.Equal(t, 5.0, quota.FlatAdmissionCacheWriteRate(quota.ComputeInput{GroupRatio: 1, ModelRatio: 5}, 5, true, true), "a request without a tariff keeps its rate")
}
