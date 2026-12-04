package test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestRefreshedAdaptorCatalog checks the published model IDs and independent
// provider tariffs through discovery and the same resolver as relay billing.
func TestRefreshedAdaptorCatalog(t *testing.T) {
	for _, tc := range []struct {
		channel int
		id      string
		scale   float64
		in      float64
		cached  float64
		out     float64
	}{
		{channeltype.OpenRouter, "z-ai/glm-5.4", ratio.MilliTokensUsd, 1.4, .26, 4.4},
		{channeltype.Zai, "glm-5.4", ratio.MilliTokensUsd, 1.4, .26, 4.4},
		{channeltype.Zhipu, "glm-5.4", ratio.MilliTokensRmb, 8, 2, 28},
		{channeltype.AliBailian, "ZHIPU/GLM-5.4", ratio.MilliTokensRmb, 8, 2, 28},
		{channeltype.StepFun, "step-5", ratio.MilliTokensRmb, 7, .7, 20},
		{channeltype.StepFun, "step-5-preview", ratio.MilliTokensRmb, 7, .35, 20},
		{channeltype.OpenRouter, "stepfun/step-5", ratio.MilliTokensUsd, 1, .1, 2.7},
		{channeltype.OpenRouter, "~z-ai/glm-latest", ratio.MilliTokensUsd, 1.4, .26, 4.4},
		{channeltype.OpenRouter, "z-ai/glm-5.3-flash", ratio.MilliTokensUsd, .15, .03, .5},
		{channeltype.OpenRouter, "~z-ai/glm-flash-latest", ratio.MilliTokensUsd, .15, .03, .5},
		{channeltype.OpenRouter, "recursive/flint-v1.1:free", ratio.MilliTokensUsd, 0, 0, 0},
		{channeltype.Novita, "tencent/hy4-flash", ratio.MilliTokensUsd, .07, .003, .281},
		{channeltype.DeepInfra, "zai-org/GLM-5.3-Flash", ratio.MilliTokensUsd, .09, .018, .30},
		{channeltype.DeepInfra, "zai-org/GLM-4.7-Flash", ratio.MilliTokensUsd, .09, .018, .40},
	} {
		a := pricingAdaptorForChannel(tc.channel)
		require.NotNil(t, a, tc.id)
		t.Run(a.GetChannelName()+"/"+tc.id, func(t *testing.T) {
			require.Contains(t, a.GetModelList(), tc.id)
			cfg, ok := a.GetDefaultModelPricing()[tc.id]
			require.True(t, ok)
			require.Positive(t, cfg.ContextLength)
			got := pricing.ResolveEffectivePricingForUsage(tc.id, 2400, 100, a)
			require.InDelta(t, tc.in, got.InputRatio/tc.scale, 1e-12)
			require.InDelta(t, tc.cached, got.CachedInputRatio/tc.scale, 1e-12)
			require.InDelta(t, tc.out, got.OutputRatio/tc.scale, 1e-12)
		})
	}
}

// TestRefreshedModelDiscoveryMetadata checks the hosted context limit and
// ensures Google's Argon redirect is described only on the old model ID.
func TestRefreshedModelDiscoveryMetadata(t *testing.T) {
	t.Run("OpenRouter MiniMax M2.5", func(t *testing.T) {
		a := pricingAdaptorForChannel(channeltype.OpenRouter)
		const id = "minimax/minimax-m2.5"
		require.Contains(t, a.GetModelList(), id)
		cfg, ok := a.GetDefaultModelPricing()[id]
		require.True(t, ok)
		// OpenRouter's only listed endpoint (DigitalOcean) publishes this limit.
		require.EqualValues(t, 65_536, cfg.ContextLength)
		require.EqualValues(t, 32_768, cfg.MaxOutputTokens)
	})
	t.Run("Gemini Developer API Argon and Carbon", func(t *testing.T) {
		a := pricingAdaptorForChannel(channeltype.GeminiOpenAICompatible)
		catalog := a.GetDefaultModelPricing()
		require.Contains(t, a.GetModelList(), "gemini-4-argon")
		require.Contains(t, a.GetModelList(), "gemini-4-carbon")
		require.Contains(t, catalog["gemini-4-argon"].Description, "routes it to gemini-4-carbon starting December 15, 2026")
		require.Contains(t, catalog["gemini-4-carbon"].Description, "Gemini 4 Carbon stable reasoning model")
		require.NotContains(t, catalog["gemini-4-carbon"].Description, "deprecates")
		require.NotContains(t, catalog["gemini-4-carbon"].Description, "routes it to")
	})
}

// TestRefreshedChatModelsKeepUpstreamWireIDs checks that newly published IDs
// are passed unchanged to the existing compatible Chat Completions converters.
func TestRefreshedChatModelsKeepUpstreamWireIDs(t *testing.T) {
	for _, tc := range []struct {
		channel int
		id      string
	}{
		{channeltype.OpenRouter, "stepfun/step-5"},
		{channeltype.Zai, "glm-5.4"},
		{channeltype.Zhipu, "glm-5.4"},
		{channeltype.StepFun, "step-5"},
		{channeltype.AliBailian, "ZHIPU/GLM-5.4"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			a := relay.GetAdaptor(channeltype.ToAPIType(tc.channel))
			require.NotNil(t, a)
			req := &model.GeneralOpenAIRequest{Model: tc.id}
			converted, err := a.ConvertRequest(ctx, relaymode.ChatCompletions, req)
			require.NoError(t, err)
			require.NotNil(t, converted)
			require.JSONEq(t, `"`+tc.id+`"`, priceRefreshModelField(t, converted))
		})
	}
}

// priceRefreshModelField returns the serialized model value of a converted request.
func priceRefreshModelField(t *testing.T, converted any) string {
	t.Helper()
	raw, err := json.Marshal(converted)
	require.NoError(t, err)
	var envelope map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &envelope))
	return string(envelope["model"])
}
