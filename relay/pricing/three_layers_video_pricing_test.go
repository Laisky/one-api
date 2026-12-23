package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// TestResolveVideoTariff_AllLayers verifies channel/provider/global fallback behavior for video pricing.
// Parameters: t is the current test handle.
// Returns: nothing; assertions fail the test on mismatch.
func TestResolveVideoTariff_AllLayers(t *testing.T) {
	const modelName = "video-three-layer-model"
	setTestGlobalModelConfigs(t, map[string]adaptor.ModelConfig{
		modelName: {
			Video: &adaptor.VideoPricingConfig{
				PerSecondUsd:   0.01,
				BaseResolution: "640x360",
			},
		},
	})

	provider := &MockAdaptor{
		name: "provider",
		pricing: map[string]adaptor.ModelConfig{
			modelName: {
				Video: &adaptor.VideoPricingConfig{
					PerSecondUsd:   0.02,
					BaseResolution: "1280x720",
				},
			},
		},
	}

	empty := &MockAdaptor{name: "empty", pricing: map[string]adaptor.ModelConfig{}}
	resolve := func(name string, block *model.VideoPricingLocal, provider adaptor.Adaptor) *adaptor.VideoPricingConfig {
		return ResolveVideoTariff(name, map[string]model.ModelConfigLocal{name: {Video: block}}, provider, time.Now()).PerSecond
	}

	cfg := resolve(modelName, &model.VideoPricingLocal{PerSecondUsd: 0.03, BaseResolution: "1920x1080"}, provider)
	require.NotNil(t, cfg)
	require.InDelta(t, 0.03, cfg.PerSecondUsd, 1e-12)
	require.Equal(t, "1920x1080", cfg.BaseResolution)

	for _, block := range []*model.VideoPricingLocal{nil, {}} {
		cfg = resolve(modelName, block, provider)
		require.NotNil(t, cfg)
		require.InDelta(t, 0.02, cfg.PerSecondUsd, 1e-12)
		require.Equal(t, "1280x720", cfg.BaseResolution)

		cfg = resolve(modelName, block, empty)
		require.NotNil(t, cfg)
		require.InDelta(t, 0.01, cfg.PerSecondUsd, 1e-12)
		require.Equal(t, "640x360", cfg.BaseResolution)
	}

	require.Nil(t, resolve("missing-video-model", nil, empty))
}
