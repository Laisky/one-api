package controller

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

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
	summary := finalizeImageQuota(baseQuota, true, "gpt-image-1-mini", "gpt-image-1-mini", usage, 1.0)

	expectedTokensFloat := computeImageUsageQuota("gpt-image-1-mini", usage, 1.0)
	expectedTokens := int64(math.Ceil(expectedTokensFloat))

	require.Equal(t, baseQuota, summary.BaseQuota)
	require.Equal(t, expectedTokens, summary.TokenQuota)
	require.Equal(t, baseQuota+expectedTokens, summary.TotalQuota)
	require.InDelta(t, expectedTokensFloat, summary.TokenQuotaFloat, 1e-6)
}

// TestFinalizeImageQuotaNoUsageKeepsBase verifies that a missing usage receipt bills only the base image quota.
func TestFinalizeImageQuotaNoUsageKeepsBase(t *testing.T) {
	t.Parallel()
	baseQuota := mustImageBaseQuota(t, 0.005, 0, 7.2, 1.0, 1)
	summary := finalizeImageQuota(baseQuota, true, "gpt-image-1-mini", "gpt-image-1-mini", nil, 1.0)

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

// TestFormatImageBillingLogIncludesDetails verifies that the image billing log line carries the pricing details.
func TestFormatImageBillingLogIncludesDetails(t *testing.T) {
	t.Parallel()
	params := imageBillingLogParams{
		OriginModel:     "gpt-image-1-mini",
		Model:           "gpt-image-1-mini",
		Size:            "1024x1024",
		Quality:         "high",
		RequestCount:    1,
		BilledCount:     1,
		ImagePriceUsd:   0.005,
		ImageTier:       7.2,
		BaseQuota:       18000,
		TokenQuota:      25366,
		TotalQuota:      43366,
		GroupRatio:      1.0,
		TokenQuotaFloat: float64(25366),
	}

	logLine := formatImageBillingLog(params)
	require.Contains(t, logLine, "model=gpt-image-1-mini")
	require.Contains(t, logLine, "size=1024x1024")
	require.Contains(t, logLine, "quality=high")
	require.Contains(t, logLine, "requested_n=1")
	require.Contains(t, logLine, "billed_n=1")
	require.Contains(t, logLine, "group_rate=1.00")
	require.Contains(t, logLine, "unit_usd=0.0360")
	require.Contains(t, logLine, "base_usd=0.0360")
	require.Contains(t, logLine, "token_usd=0.0507")
	require.Contains(t, logLine, "total_usd=0.0867")
}
