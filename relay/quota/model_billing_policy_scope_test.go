package quota_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/aiproxy"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// TestModelBillingPolicyReceiptScope pins which settling providers flag a receipt
// their tariff cannot price. OpenAI flags a processing tier the model does not
// sell and a long context without a published price; a hosted provider bills by its
// own tariff; an unknown provider stays conservative for every model with a policy.
// Parameter t reports failures; nothing returns.
func TestModelBillingPolicyReceiptScope(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		provider func() adaptor.Adaptor
		native   bool
		// prices reports whether the provider supplies a catalog at all, and tiers
		// whether that catalog sells OpenAI's processing tiers.
		prices, tiers bool
	}{
		{"missing", func() adaptor.Adaptor { return nil }, true, false, false},
		{"native_openai", func() adaptor.Adaptor { return &openai.Adaptor{ChannelType: channeltype.OpenAI} }, true, true, true},
		{"unset_openai", func() adaptor.Adaptor { return &openai.Adaptor{} }, true, true, false},
		{"azure", func() adaptor.Adaptor { return &openai.Adaptor{ChannelType: channeltype.Azure} }, false, true, false},
		{"openai_compatible", func() adaptor.Adaptor { return &openai.Adaptor{ChannelType: channeltype.OpenAICompatible} }, false, true, false},
		{"aiproxy", func() adaptor.Adaptor { return &aiproxy.Adaptor{} }, false, true, false},
	}
	models := []struct {
		name          string
		declared      bool
		fast          bool // fast processing has a published price
		estimatedLong bool // the long-context price is unpublished
	}{
		{"gpt-6.1-terra", true, true, false},
		{" GPT-6.1-Terra ", true, false, false}, // a non-canonical ID has no catalog price
		{"gpt-6-cyber", true, false, false},
		{"\tGPT-6-CYBER ", true, false, false},
		{"gpt-6-sol", false, true, false},
		{"gpt-5.6-cyber", true, false, true},
	}
	receipts := []struct {
		name     string
		usage    model.Usage
		tierOnly bool
	}{
		{"fast_service_tier", model.Usage{PromptTokens: 1000, CompletionTokens: 10, ServiceTier: "fast"}, true},
		{"padded_priority_tier", model.Usage{PromptTokens: 1000, CompletionTokens: 10, ServiceTier: " Priority "}, true},
		{"standard_service_tier", model.Usage{PromptTokens: 1000, CompletionTokens: 10, ServiceTier: " DEFAULT "}, false},
		{"long_context_cache_write", model.Usage{PromptTokens: 300_000, CompletionTokens: 10, CacheWrite5mTokens: 1000}, false},
		{"short_context_cache_write", model.Usage{PromptTokens: 272_000, CompletionTokens: 10, CacheWrite5mTokens: 1000}, false},
	}
	for _, providerCase := range providers {
		for _, modelCase := range models {
			for _, receiptCase := range receipts {
				name := providerCase.name + "/" + modelCase.name + "/" + receiptCase.name
				usage := receiptCase.usage
				result := quota.Compute(quota.ComputeInput{
					Usage: &usage, ModelName: modelCase.name, ModelRatio: 2 * ratio.MilliTokensUsd,
					GroupRatio: 1, PricingAdaptor: providerCase.provider(),
				})
				guarded := providerCase.native && (modelCase.declared || providerCase.prices)
				want := guarded && receiptCase.tierOnly && !(providerCase.tiers && modelCase.fast)
				if receiptCase.name == "long_context_cache_write" {
					want = guarded && providerCase.prices && modelCase.estimatedLong
				}
				require.Equal(t, want, result.UnpricedUsage, name)
				require.Positive(t, result.TotalQuota, name)
			}
		}
	}
}
