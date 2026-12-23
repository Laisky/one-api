package quota_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// referenceInput prices 1,000 input and 100 output tokens of modelName at $2 and $10
// per million, 1,500 quota at the standard tariff. Parameters: provider is the pricing
// adaptor, modelName the billed model, requested the stated tier and reported the
// receipt's.
func referenceInput(provider adaptor.Adaptor, modelName, requested, reported string) quota.ComputeInput {
	return quota.ComputeInput{ModelName: modelName, ModelRatio: 2 * ratio.MilliTokensUsd, GroupRatio: 1, PricingAdaptor: provider,
		RequestTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), ServiceTier: requested,
		ChannelModelConfigs: map[string]modelcfg.ModelConfigLocal{modelName: {Ratio: 2 * ratio.MilliTokensUsd, CompletionRatio: 5}},
		Usage:               &model.Usage{PromptTokens: 1000, CompletionTokens: 100, ServiceTier: reported}}
}

// TestReferenceServiceTierPrices checks who pays an estimated price for a tier that
// the channel does not price. A third party without a published price pays OpenAI's
// multiple; a provider that reports the request's cost pays at least that cost and no
// invented multiple; first-party receipts keep their own rules.
func TestReferenceServiceTierPrices(t *testing.T) {
	t.Parallel()
	third := &openai.Adaptor{ChannelType: channeltype.OpenAICompatible}
	for _, tc := range []struct {
		name     string
		provider adaptor.Adaptor
		model    string
		// requested and reported are the stated and the received tier.
		requested, reported string
		costUSD             float64
		charge              int64
		estimated           bool
	}{
		{name: "same model", provider: third, model: "gpt-6-sol", requested: "fast", charge: 3_000, estimated: true},
		{name: "same model at 1.75", provider: third, model: "gpt-4.1-mini", requested: "priority", reported: "priority", charge: 2_625, estimated: true},
		{name: "promotional multiple", provider: third, model: "gpt-6.2-sol", requested: "ultrafast", charge: 4_500, estimated: true},
		{name: "unlisted model", provider: third, model: "kimi-next", requested: "priority", charge: 3_750, estimated: true},
		{name: "discount is not assumed", provider: third, model: "gpt-6-sol", requested: "flex", reported: "flex", charge: 1_500},
		{name: "provider's own name", provider: third, model: "kimi-next", reported: "on_demand", charge: 1_500},
		{name: "standard", provider: third, model: "gpt-6-sol", requested: "fast", reported: "standard", charge: 1_500},
		{name: "reported cost below the tariff", provider: &openrouter.Adaptor{}, model: "openai/gpt-6-sol", requested: "priority", costUSD: 0.0001, charge: 1_500},
		{name: "reported cost above the tariff", provider: &openrouter.Adaptor{}, model: "openai/gpt-6-sol", requested: "priority", costUSD: 0.02, charge: 10_000},
		{name: "cost is missing", provider: &openrouter.Adaptor{}, model: "openai/gpt-6-sol", requested: "priority", charge: 3_000, estimated: true},
		{name: "azure deployment default", provider: &openai.Adaptor{ChannelType: channeltype.Azure}, model: "gpt-6.1-terra", reported: "priority", charge: 3_000, estimated: true},
		{name: "claude capacity commitment", provider: &anthropic.Adaptor{}, model: "claude-opus-5-6", reported: "priority", charge: 1_500},
		{name: "capacity commitment of another messages model", provider: &anthropic.Adaptor{}, model: "kimi-next", reported: "priority", charge: 1_500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := referenceInput(tc.provider, tc.model, tc.requested, tc.reported)
			input.Usage.UpstreamCostUSD = tc.costUSD
			result := quota.Compute(input)
			require.Equal(t, tc.charge, result.TotalQuota)
			require.Equal(t, tc.estimated, result.UpperBoundReason != "")
			require.False(t, result.UnpricedUsage, "the estimate settles; it does not keep the whole reservation")
		})
	}
}

// TestReferenceServiceTierFreeGroup proves that a free group stays free and unlabelled.
func TestReferenceServiceTierFreeGroup(t *testing.T) {
	t.Parallel()
	input := referenceInput(&openai.Adaptor{ChannelType: channeltype.OpenAICompatible}, "gpt-6-sol", "fast", "")
	input.GroupRatio = 0
	result := quota.Compute(input)
	require.Zero(t, result.TotalQuota)
	require.Empty(t, result.UpperBoundReason)
}

// TestReferenceServiceTierScalesEmbeddingModalities checks that a paid tier scales the
// modality prices of an embedding block, at admission and settlement.
func TestReferenceServiceTierScalesEmbeddingModalities(t *testing.T) {
	t.Parallel()
	input := referenceInput(&openai.Adaptor{ChannelType: channeltype.OpenAICompatible}, "embedding-next", "", "")
	input.ChannelModelConfigs["embedding-next"] = modelcfg.ModelConfigLocal{Ratio: 2 * ratio.MilliTokensUsd,
		Embedding: &modelcfg.EmbeddingPricingLocal{ImageTokenRatio: 6 * ratio.MilliTokensUsd, UsdPerDocumentPage: 0.001}}
	input.Usage = &model.Usage{PromptTokens: 1000, EmbeddingMedia: &model.EmbeddingMediaItems{Images: 1, Documents: 1},
		PromptTokensDetails: &model.UsagePromptTokensDetails{TextTokens: 400, ImageTokens: 600, DocumentPages: 2}}
	// 400 text tokens at $2, 600 image tokens at $6 and 2 pages at $.001.
	const standard = 400 + 1_800 + 1_000
	require.EqualValues(t, standard, quota.Compute(input).TotalQuota)
	held := quota.EstimateEmbeddingAdmission(input, 1_000)
	input.ServiceTier = "priority"
	require.EqualValues(t, standard*5/2, quota.Compute(input).TotalQuota)
	require.InDelta(t, float64(held)*2.5, float64(quota.EstimateEmbeddingAdmission(input, 1_000)), 3)
}
