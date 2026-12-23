package alibailian_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/ali"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// publishedBand is one input band of a Beijing Model Studio tariff in CNY per
// million tokens. A zero cached price means no confirmed cache discount, so a
// cache hit bills at the band's input price.
type publishedBand struct {
	threshold             int
	input, output, cached float64
}

// aliBailianPublishedTariffs pins the published Beijing tariff of the 28 IDs
// whose ali and alibailian prices diverged on 2026-11-24. Cache prices apply
// to models the context-cache page lists for implicit cache (the price list
// defers cache support to that page), at the documented share of input.
// deepseek-v4-pro's hit price is console-only, so it carries none. Sources:
// https://web.archive.org/web/20261006125822/https://help.aliyun.com/zh/model-studio/model-pricing
// https://web.archive.org/web/20260119052546/https://help.aliyun.com/zh/model-studio/model-pricing
// https://web.archive.org/web/20260827135845/https://help.aliyun.com/zh/model-studio/context-cache
// https://help.aliyun.com/zh/model-studio/context-cache
var aliBailianPublishedTariffs = map[string][]publishedBand{
	"deepseek-r1":                 {{0, 4, 16, 0.8}},
	"deepseek-v3":                 {{0, 2, 8, 0.4}},
	"deepseek-v3.2":               {{0, 2, 3, 0.4}},
	"deepseek-v4-flash":           {{0, 1, 2, 0.2}},
	"deepseek-v4-pro":             {{0, 12, 24, 0}},
	"kimi/kimi-k3":                {{0, 20, 100, 2}},
	"qvq-max":                     {{0, 8, 32, 0}},
	"qwen-coder-plus":             {{0, 3.5, 7, 0}},
	"qwen-coder-plus-latest":      {{0, 3.5, 7, 0}},
	"qwen-coder-turbo":            {{0, 2, 6, 0}},
	"qwen-coder-turbo-latest":     {{0, 2, 6, 0}},
	"qwen-mt-turbo":               {{0, 0.7, 1.95, 0}},
	"qwen-omni-turbo":             {{0, 0.4, 1.6, 0}},
	"qwen-vl-max":                 {{0, 1.6, 4, 0.32}},
	"qwen-vl-plus":                {{0, 0.8, 2, 0.16}},
	"qwen3-coder-next":            {{0, 1, 4, 0}, {32001, 1.5, 6, 0}, {128001, 2.5, 10, 0}},
	"qwen3-max-preview":           {{0, 6, 24, 1.2}, {32001, 10, 40, 2}, {128001, 15, 60, 3}},
	"qwen3-omni-flash":            {{0, 1.8, 6.9, 0}},
	"qwen3.5-omni-plus":           {{0, 7, 40, 0}},
	"qwen3-vl-235b-a22b-instruct": {{0, 2, 8, 0}},
	"qwen3-vl-235b-a22b-thinking": {{0, 2, 20, 0}},
	"qwen3-vl-30b-a3b-instruct":   {{0, 0.75, 3, 0}},
	"qwen3-vl-30b-a3b-thinking":   {{0, 0.75, 7.5, 0}},
	"qwen3-vl-32b-instruct":       {{0, 2, 8, 0}},
	"qwen3-vl-32b-thinking":       {{0, 2, 20, 0}},
	"qwen3-vl-8b-instruct":        {{0, 0.5, 2, 0}},
	"qwen3-vl-8b-thinking":        {{0, 0.5, 5, 0}},
	"qwq-32b-preview":             {{0, 2, 6, 0}},
	"qwq-plus":                    {{0, 1.6, 4, 0}},
}

// TestAliBailianSharedModelsBillPublishedTariff verifies that both the native
// ali and the compatible alibailian catalogs bill every pinned model at its
// published Beijing input, output and cache-hit price in each band, so the
// parity check cannot be satisfied by copying a wrong price to both hosts. It
// accepts t and returns nothing.
func TestAliBailianSharedModelsBillPublishedTariff(t *testing.T) {
	t.Parallel()
	catalogs := map[string]map[string]adaptor.ModelConfig{
		"ali":        (&ali.Adaptor{}).GetDefaultModelPricing(),
		"alibailian": (&openai.Adaptor{ChannelType: channeltype.AliBailian}).GetDefaultModelPricing(),
	}
	const tolerance = 1e-9
	for host, catalog := range catalogs {
		for id, bands := range aliBailianPublishedTariffs {
			cfg, ok := catalog[id]
			require.True(t, ok, "%s must serve %s", host, id)
			require.Len(t, cfg.Tiers, len(bands)-1, "%s/%s input bands", host, id)
			for i, band := range bands {
				in, completion, cached := cfg.Ratio, cfg.CompletionRatio, cfg.CachedInputRatio
				if i > 0 {
					tier := cfg.Tiers[i-1]
					require.Equal(t, band.threshold, tier.InputTokenThreshold, "%s/%s band %d threshold", host, id, i)
					in, completion, cached = tier.Ratio, tier.CompletionRatio, tier.CachedInputRatio
				}
				require.InDelta(t, band.input, in/ratio.MilliTokensRmb, tolerance, "%s/%s band %d input", host, id, i)
				require.InDelta(t, band.output, in*completion/ratio.MilliTokensRmb, tolerance, "%s/%s band %d output", host, id, i)
				require.InDelta(t, band.cached, cached/ratio.MilliTokensRmb, tolerance, "%s/%s band %d cache hit", host, id, i)
			}
		}
	}
}
