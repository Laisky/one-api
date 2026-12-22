package openai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// TestModelBillingPoliciesMatchCatalog keeps every policy entry anchored to the
// explicit catalog it qualifies. Parameter t reports failures; nothing returns.
func TestModelBillingPoliciesMatchCatalog(t *testing.T) {
	t.Parallel()
	require.NotEmpty(t, modelBillingPolicies)
	for name, policy := range modelBillingPolicies {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, normalizedModelName(name), name, "policy keys are normalized model IDs")
			cfg, cataloged := ModelRatios[name]
			require.True(t, cataloged, "every policy entry must exist in ModelRatios")
			require.Equal(t, IsNativeOnlyModel(name), policy.NativeTariffOnly,
				"native tariff scoping must agree with the native-only catalog")
			if policy.CacheWritePriceEstimated {
				require.InDelta(t, 1.25, cfg.CacheWrite5mRatio/cfg.Ratio, 1e-9, "an unpublished write uses OpenAI's generic rule")
			}
			if policy.LongContextPriceEstimated {
				require.Len(t, cfg.Tiers, 1, "an unpublished long context still needs a tier, or it bills the short price")
				require.Equal(t, 272_001, cfg.Tiers[0].InputTokenThreshold)
				require.InDelta(t, 2, cfg.Tiers[0].Ratio/cfg.Ratio, 1e-9)
				require.InDelta(t, 2, cfg.Tiers[0].CachedInputRatio/cfg.CachedInputRatio, 1e-9)
				require.InDelta(t, 1.5, cfg.Tiers[0].Ratio*cfg.Tiers[0].CompletionRatio/(cfg.Ratio*cfg.CompletionRatio), 1e-9)
			}
		})
	}
}

// TestModelBillingPolicyPredicates checks the exported policy predicates across
// policy and ordinary models, model-ID spellings and channel types. Parameter
// t reports failures; nothing returns.
func TestModelBillingPolicyPredicates(t *testing.T) {
	t.Parallel()
	type expectation struct {
		declared, capture, nativeOnly, estimatedLong bool
	}
	terra := expectation{declared: true, capture: true}
	gpt62 := expectation{declared: true, capture: true, nativeOnly: true}
	cyber := gpt62
	modelCases := []struct {
		model string
		want  expectation
	}{
		{"gpt-6.2-astra", gpt62},
		{" GPT-6.2-SOL ", gpt62},
		{"gpt-6.1-terra", terra},
		{" GPT-6.1-Terra ", terra},
		{"gpt-6-cyber", cyber},
		{"\tGPT-6-CYBER\n", cyber},
		{"gpt-6-sol", expectation{}},
		{"gpt-6.1-sol", expectation{}},
		{"gpt-5.6-cyber", expectation{declared: true, estimatedLong: true}},
		{"gpt-6-cyber-preview", expectation{}},
		{"gpt-6.2-sol-2026-11-17", expectation{}},
		{"", expectation{}},
	}
	channelCases := []struct {
		name        string
		channelType int
		native      bool
	}{
		{"openai", channeltype.OpenAI, true},
		{"unset", 0, false},
		{"azure", channeltype.Azure, false},
		{"openai_compatible", channeltype.OpenAICompatible, false},
		{"aiproxy", channeltype.AIProxy, false},
		{"groq", channeltype.Groq, false},
		{"openrouter", channeltype.OpenRouter, false},
	}

	for _, modelCase := range modelCases {
		catalog, declared := CatalogModelBillingPolicy(modelCase.model)
		require.Equal(t, modelCase.want.declared, declared, modelCase.model)
		installed, installedDeclared := adaptor.LookupModelBillingPolicy(modelCase.model)
		require.Equal(t, declared, installedDeclared, "quota sees the same catalog: %q", modelCase.model)
		require.Equal(t, catalog, installed, modelCase.model)
		require.Equal(t, modelCase.want.nativeOnly, catalog.NativeTariffOnly, modelCase.model)
		require.Equal(t, modelCase.want.estimatedLong, catalog.LongContextPriceEstimated, modelCase.model)

		for _, channelCase := range channelCases {
			name := channelCase.name + "/" + modelCase.model
			_, nativeDeclared := NativeModelBillingPolicy(channelCase.channelType, modelCase.model)
			enforced := channelCase.native && modelCase.want.declared
			require.Equal(t, enforced, nativeDeclared, name)
			require.Equal(t, enforced && modelCase.want.capture, CapturesRawUsageReceipt(channelCase.channelType, modelCase.model), name)
		}
	}
}

// TestServiceTierRequestAdmission checks which service_tier each provider and
// model receives: OpenAI is always told the tier, OpenAI and Azure refuse a tier
// without a price, and other providers receive exactly what the caller sent.
// Parameter t reports failures.
func TestServiceTierRequestAdmission(t *testing.T) {
	t.Parallel()
	operator := map[string]adaptor.ServiceTierPricing{"flex": {Multiplier: 0.5}}
	const chat, responses = false, true
	for _, tc := range []struct {
		name        string
		channelType int
		model       string
		responses   bool
		operator    map[string]adaptor.ServiceTierPricing
		requested   *string
		want        *string
		refusal     string
	}{
		{name: "native_omitted_states_default", channelType: channeltype.OpenAI, model: "gpt-6.2-astra", responses: responses, want: stringRef("default")},
		{name: "native_empty_states_default", channelType: channeltype.OpenAI, model: "gpt-6.1-terra", responses: responses, requested: stringRef(""), want: stringRef("default")},
		{name: "native_spelling", channelType: channeltype.OpenAI, model: " GPT-6-SOL ", responses: responses, requested: stringRef(" DEFAULT "), want: stringRef("default")},
		{name: "native_fast", channelType: channeltype.OpenAI, model: "gpt-6.2-sol", responses: responses, requested: stringRef("Fast"), want: stringRef("fast")},
		{name: "native_priority", channelType: channeltype.OpenAI, model: "gpt-6.1-terra", responses: responses, requested: stringRef("priority"), want: stringRef("priority")},
		{name: "native_flex", channelType: channeltype.OpenAI, model: "gpt-6-sol", responses: responses, requested: stringRef("flex"), want: stringRef("flex")},
		{name: "native_flex_not_sold", channelType: channeltype.OpenAI, model: "gpt-6.2-sol", responses: responses, requested: stringRef("flex"), refusal: `service_tier "flex" has no price`},
		{name: "native_scale", channelType: channeltype.OpenAI, model: "gpt-6-sol", responses: responses, requested: stringRef("scale"), refusal: `service_tier "scale" has no price`},
		{name: "native_auto", channelType: channeltype.OpenAI, model: "gpt-6-sol", responses: responses, requested: stringRef("auto"), want: stringRef("auto")},
		{name: "native_auto_standard_only", channelType: channeltype.OpenAI, model: "gpt-6-cyber", responses: responses, requested: stringRef("auto"), want: stringRef("default")},
		{name: "native_cyber_fast", channelType: channeltype.OpenAI, model: "GPT-6-Cyber", responses: responses, requested: stringRef("fast"), refusal: `service_tier "fast" has no price`},
		{name: "native_chat_latest_fast", channelType: channeltype.OpenAI, model: "chat-latest", responses: responses, requested: stringRef("fast"), refusal: "has no price"},
		{name: "native_ultrafast", channelType: channeltype.OpenAI, model: "gpt-6-astra", responses: responses, requested: stringRef("ultrafast"), want: stringRef("ultrafast")},
		{name: "native_ultrafast_on_chat", channelType: channeltype.OpenAI, model: "gpt-6-astra", responses: chat, requested: stringRef("ultrafast"), refusal: "only through the Responses API"},
		{name: "native_unknown_model_omitted", channelType: channeltype.OpenAI, model: "self-hosted-model", responses: chat},
		{name: "native_unknown_model_fast", channelType: channeltype.OpenAI, model: "self-hosted-model", responses: chat, requested: stringRef("fast"), refusal: "has no price"},
		{name: "azure_omitted", channelType: channeltype.Azure, model: "gpt-6-sol", responses: responses},
		{name: "azure_priority", channelType: channeltype.Azure, model: "gpt-6-sol", responses: responses, requested: stringRef("priority"), want: stringRef("priority")},
		{name: "azure_auto", channelType: channeltype.Azure, model: "gpt-6-sol", responses: responses, requested: stringRef("auto"), want: stringRef("auto")},
		{name: "azure_unsold", channelType: channeltype.Azure, model: "gpt-6.1-terra", responses: responses, requested: stringRef("fast"), refusal: "has no price"},
		{name: "compatible_untouched", channelType: channeltype.OpenAICompatible, model: "gpt-6-sol", responses: responses, requested: stringRef("Fast"), want: stringRef("Fast")},
		{name: "compatible_ultrafast_on_chat", channelType: channeltype.OpenAICompatible, model: "gpt-6-sol", responses: chat, requested: stringRef("ultrafast"), want: stringRef("ultrafast")},
		{name: "compatible_operator_fast", channelType: channeltype.OpenAICompatible, model: "gpt-6-sol", responses: responses,
			operator: map[string]adaptor.ServiceTierPricing{"priority": {Multiplier: 3}}, requested: stringRef("fast"), want: stringRef("fast")},
		{name: "compatible_omitted", channelType: channeltype.OpenAICompatible, model: "gpt-6.1-terra", responses: responses},
		{name: "compatible_operator_price", channelType: channeltype.OpenAICompatible, model: "gpt-6-sol", operator: operator, requested: stringRef("flex"), want: stringRef("flex")},
		{name: "compatible_operator_unlisted", channelType: channeltype.OpenAICompatible, model: "gpt-6-sol", operator: operator, requested: stringRef("fast"), want: stringRef("fast")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := (&Adaptor{ChannelType: tc.channelType}).GetDefaultModelPricing()[normalizedModelName(tc.model)]
			if tc.operator != nil {
				cfg.ServiceTiers = tc.operator
			}
			got, err := ServiceTierRequest{ChannelType: tc.channelType, Model: tc.model, Config: cfg,
				Responses: tc.responses, Requested: tc.requested}.Resolve()
			if tc.refusal != "" {
				require.ErrorContains(t, err, tc.refusal)
				require.True(t, adaptor.IsUnbillableRequestControl(err), "the caller must get HTTP 400")
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestRegionalProcessingSurcharge checks which hosts and models pay OpenAI's
// regional surcharge. Parameter t reports failures.
func TestRegionalProcessingSurcharge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		info meta.Meta
		want float64
	}{
		{"us", meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://us.api.openai.com", ActualModelName: "gpt-6-sol"}, 1.1},
		{"eu_path_and_case", meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://EU.api.openai.com/v1/", ActualModelName: "gpt-5.4"}, 1.1},
		{"unknown_model", meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://jp.api.openai.com", ActualModelName: "gpt-7"}, 1.1},
		{"realtime_generation_after_launch", meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://us.api.openai.com", ActualModelName: "gpt-realtime-2.1"}, 1.1},
		{"global", meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://api.openai.com", ActualModelName: "gpt-6-sol"}, 1},
		{"lookalike_host", meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://us.api.openai.com.example.com", ActualModelName: "gpt-6-sol"}, 1},
		{"older_model", meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://us.api.openai.com", ActualModelName: "gpt-5.2"}, 1},
		{"older_model_variant", meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://us.api.openai.com", ActualModelName: "gpt-4.1-mini-2025-04-14"}, 1},
		{"other_provider", meta.Meta{ChannelType: channeltype.OpenAICompatible, BaseURL: "https://us.api.openai.com", ActualModelName: "gpt-6-sol"}, 1},
		{"azure", meta.Meta{ChannelType: channeltype.Azure, BaseURL: "https://us.api.openai.com", ActualModelName: "gpt-6-sol"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.InDelta(t, tc.want, adaptor.ResidencyMultiplier(&Adaptor{ChannelType: tc.info.ChannelType}, &tc.info), 1e-12)
		})
	}
}
