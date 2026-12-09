package quota_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/quota"
)

// TestEstimateEmbeddingAdmissionUsesEffectiveTierTariff checks that the hold
// uses the same effective tariff as quota settlement for its buffer and the
// difference between token-based and unit-based prices.
func TestEstimateEmbeddingAdmissionUsesEffectiveTierTariff(t *testing.T) {
	const name = "fixture-embedding"
	const imageUnitQuota = 100000
	const bufferTokens = 500
	provider := &stubQuotaAdaptor{pricing: map[string]adaptor.ModelConfig{name: {
		Ratio: 1, Embedding: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 1, ImageTokenRatio: 3,
			UsdPerImage: float64(imageUnitQuota) / billingratio.QuotaPerUsd},
	}}}
	configs := map[string]model.ModelConfigLocal{name: {Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 5}}}}
	at := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	images := &relaymodel.EmbeddingMediaItems{Images: 1}
	for _, tc := range []struct {
		name                  string
		usage                 *relaymodel.Usage
		imageTokens           int64
		textRatio, imageRatio int64
		unitTopUp             bool
	}{
		{"allowance_above_threshold", quota.EmbeddingAdmissionUsage(10, images), 16384, 5, 5, true},
		{"measured_at_threshold", &relaymodel.Usage{PromptTokens: 1000,
			PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: 10, ImageTokens: 990},
			EmbeddingMedia:      &relaymodel.EmbeddingMediaItems{Images: 1, Measured: true}}, 990, 5, 5, false},
		{"measured_below_threshold", &relaymodel.Usage{PromptTokens: 999,
			PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: 10, ImageTokens: 989},
			EmbeddingMedia:      &relaymodel.EmbeddingMediaItems{Images: 1, Measured: true}}, 989, 1, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := quota.ComputeInput{Usage: tc.usage, ModelName: name, ModelRatio: 1, GroupRatio: 1,
				ChannelModelConfigs: configs, PricingAdaptor: provider, RequestTime: at}
			tokenHold := 10*tc.textRatio + tc.imageTokens*tc.imageRatio
			require.Equal(t, tokenHold, quota.Compute(input).TotalQuota)
			want := tokenHold + bufferTokens*tc.imageRatio
			if tc.unitTopUp {
				want += max(imageUnitQuota-tc.imageTokens*tc.imageRatio, 0)
			}
			hold := quota.EstimateEmbeddingAdmission(input, bufferTokens)
			require.Equal(t, want, hold)
			if tc.unitTopUp {
				input.Usage = &relaymodel.Usage{PromptTokens: 10, EmbeddingMedia: images,
					PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: 10, ImageCount: 1}}
				settled := quota.Compute(input).TotalQuota
				require.EqualValues(t, imageUnitQuota+10, settled)
				require.GreaterOrEqual(t, hold, settled)
			}
		})
	}
}

// TestEstimateEmbeddingAdmissionUsesEffectiveWindowTariff checks that a
// window's own tiers apply to the buffer at the captured request time.
func TestEstimateEmbeddingAdmissionUsesEffectiveWindowTariff(t *testing.T) {
	const name = "fixture-embedding"
	provider := &stubQuotaAdaptor{pricing: map[string]adaptor.ModelConfig{name: {
		Ratio: 1, Embedding: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 1, ImageTokenRatio: 3},
	}}}
	configs := map[string]model.ModelConfigLocal{name: {TimeWindows: []model.TimeWindowLocal{{
		Name: "day", TimeZone: "UTC", DateFrom: "2026-12-08", Ranges: []model.ClockRangeLocal{{Start: "00:00", End: "00:00"}},
		Overlay: model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 7}}},
	}}}}
	input := quota.ComputeInput{Usage: quota.EmbeddingAdmissionUsage(10, &relaymodel.EmbeddingMediaItems{Images: 1}),
		ModelName: name, GroupRatio: 1, ChannelModelConfigs: configs, PricingAdaptor: provider}
	for _, tc := range []struct {
		date int
		want int64
	}{{7, 10 + (16384+500)*3}, {8, (10 + 16384 + 500) * 7}} {
		input.RequestTime = time.Date(2026, 12, tc.date, 0, 0, 0, 0, time.UTC)
		input.ModelRatio = pricing.ResolveModelRatioAt(name, configs, nil, provider, input.RequestTime)
		require.Equal(t, tc.want, quota.EstimateEmbeddingAdmission(input, 500), "Dec %d", tc.date)
	}
}
