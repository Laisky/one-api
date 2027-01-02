package alibailian_test

import (
	"testing"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/ali"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/stretchr/testify/require"
)

// TestJanuaryAlibabaCatalog verifies exact IDs, price units and route separation.
func TestJanuaryAlibabaCatalog(t *testing.T) {
	t.Parallel()
	native := &ali.Adaptor{}
	compatible := &openai.Adaptor{ChannelType: channeltype.AliBailian}
	for _, tc := range []struct {
		id            string
		in, read, out float64
		native        bool
	}{
		{"qwen4-35b-a3b", .4, .02, 2.4, true},
		{"antdigital/ling-3.2-air", .5, .1, 1.5, false},
		{"MiniMax/MiniMax-M4", 5, .3, 20, false},
		{"stepfun/step-5", 7, .7, 20, false},
		{"glm-5.4", 8, 2, 28, false},
		{"vanchin/deepseek-v4.1-flash-1017", 2, .04, 8, false},
		{"vanchin/deepseek-v4.1-flash-1214", 2, .04, 8, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			cfg, ok := compatible.GetDefaultModelPricing()[tc.id]
			require.True(t, ok)
			require.Contains(t, compatible.GetModelList(), tc.id)
			require.InDelta(t, tc.in, cfg.Ratio/ratio.MilliTokensRmb, 1e-12)
			require.InDelta(t, tc.read, cfg.CachedInputRatio/ratio.MilliTokensRmb, 1e-12)
			require.InDelta(t, tc.out, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensRmb, 1e-12)
			require.Empty(t, cfg.TimeWindows)
			require.Zero(t, cfg.CacheWrite5mRatio)
			require.Zero(t, cfg.CacheWrite1hRatio)
			if tc.native {
				nc, ok := native.GetDefaultModelPricing()[tc.id]
				require.True(t, ok)
				require.Equal(t, cfg.Ratio, nc.Ratio)
				require.Equal(t, cfg.CachedInputRatio, nc.CachedInputRatio)
				require.Equal(t, cfg.CompletionRatio, nc.CompletionRatio)
				require.Equal(t, []string{"text"}, nc.InputModalities)
			} else {
				require.NotContains(t, native.GetModelList(), tc.id)
			}
		})
	}
	for id, rate := range map[string]float64{"qwen3.7-text-embedding": .5, "qwen3.7-text-embedding-flash": .125} {
		for _, models := range []map[string]adaptor.ModelConfig{native.GetDefaultModelPricing(), compatible.GetDefaultModelPricing()} {
			cfg, ok := models[id]
			require.True(t, ok, id)
			require.NotNil(t, cfg.Embedding)
			require.InDelta(t, rate, cfg.Embedding.TextTokenRatio/ratio.MilliTokensRmb, 1e-12)
			require.EqualValues(t, 128000, cfg.ContextLength)
			require.Equal(t, []string{"text"}, cfg.InputModalities)
		}
	}
}
