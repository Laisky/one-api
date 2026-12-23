package controller

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestCalculateImageBaseQuotaPerImage verifies that the base image quota scales with the tier and image count.
func TestCalculateImageBaseQuotaPerImage(t *testing.T) {
	t.Parallel()
	baseQuota := mustImageBaseQuota(t, 0.005, 0, 7.2, 1.0, 2)
	require.Equal(t, int64(36000), baseQuota)
}

// TestFinalizeImageQuotaAddsTokens verifies that reported token usage is added on top of the base image quota.
func TestFinalizeImageQuotaAddsTokens(t *testing.T) {
	t.Parallel()
	usage := &relaymodel.Usage{
		PromptTokens:     437,
		CompletionTokens: 6208,
		PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{
			TextTokens:  49,
			ImageTokens: 388,
		},
	}

	baseQuota := mustImageBaseQuota(t, 0.005, 0, 7.2, 1.0, 1)
	summary := finalizeImageQuota(baseQuota, true, "gpt-image-1-mini", usage, 1.0, adaptor.ModelConfig{})

	expectedTokens := int64(math.Ceil(computeImageUsageQuota("gpt-image-1-mini", usage, 1.0)))

	require.Equal(t, baseQuota, summary.BaseQuota)
	require.Equal(t, expectedTokens, summary.TokenQuota)
	require.Equal(t, baseQuota+expectedTokens, summary.TotalQuota)
}

// TestFinalizeImageQuotaNoUsageKeepsBase verifies that a missing usage receipt bills only the base image quota.
func TestFinalizeImageQuotaNoUsageKeepsBase(t *testing.T) {
	t.Parallel()
	baseQuota := mustImageBaseQuota(t, 0.005, 0, 7.2, 1.0, 1)
	summary := finalizeImageQuota(baseQuota, true, "gpt-image-1-mini", nil, 1.0, adaptor.ModelConfig{})

	require.Equal(t, baseQuota, summary.TotalQuota)
	require.Equal(t, int64(0), summary.TokenQuota)
}

// TestComputeImageUsageQuotaGptImage2Buckets verifies the gpt-image-2 text, image, cached, and output token buckets.
func TestComputeImageUsageQuotaGptImage2Buckets(t *testing.T) {
	t.Parallel()
	usage := &relaymodel.Usage{
		PromptTokens:     150,
		CompletionTokens: 200,
		PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{
			TextTokens:   100,
			ImageTokens:  50,
			CachedTokens: 30,
		},
	}

	got := computeImageUsageQuota("gpt-image-2", usage, 1.0)
	want := (80.0*5.0 + 20.0*1.25 + 40.0*8.0 + 10.0*2.0 + 200.0*30.0) * billingratio.MilliTokensUsd

	require.InDelta(t, want, got, 1e-9)
	require.InDelta(t, want, computeImageUsageQuota("gpt-image-2-2026-04-21", usage, 1.0), 1e-9)
}

// TestImageLogContent verifies that the consume log of an image request states its size,
// counts, prices and token costs.
func TestImageLogContent(t *testing.T) {
	t.Parallel()
	job := imageJob{
		visible: "gpt-image-1-mini", model: "gpt-image-1-mini",
		request:   &relaymodel.ImageRequest{Size: "1024x1024", Quality: "high"},
		requested: 1, rendered: imageRendered{Count: 1},
		unitUsd: 0.005, tier: 7.2, billed: billedGroup{Ratio: 1, Group: 1, Residency: 1},
		charge: imageQuotaSummary{BaseQuota: 18000, TokenQuota: 25366, TotalQuota: 43366},
	}
	require.Equal(t, "image model=gpt-image-1-mini size=1024x1024 quality=high requested_n=1 billed_n=1 "+
		"total_usd=0.0867 group_rate=1.00 unit_usd=0.0360 tier=7.20 base_usd=0.0360 token_usd=0.0507", job.logContent())
}
