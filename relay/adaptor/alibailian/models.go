package alibailian

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// Model definitions are maintained by provider family in models_*.go.
// This file is the central catalog entry point; add a family here only when needed.
// Provider-specific prices, unknown fields, and retained historical IDs remain distinct.
// Source: https://help.aliyun.com/zh/model-studio/model-pricing
// ModelRatios contains each provider model exactly once, with no patch overlays.
var ModelRatios = adaptor.JoinModelCatalogs(
	deepseekModels(),
	embeddingModels(),
	glmModels(),
	kimiModels(),
	lingModels(),
	mimoModels(),
	minimaxModels(),
	qwenAudioModels(),
	qwenChatModels(),
	qwenCoderModels(),
	qwenMathModels(),
	qwenOpenWeightsModels(),
	qwenTranslationModels(),
	qwenVisionModels(),
	stepfunModels(),
	utilityModels(),
	xingModels(),
)

// ModelList retains the existing channel discovery interface.
var ModelList = adaptor.GetModelListFromPricing(ModelRatios)

// AlibailianToolingDefaults holds the CNY prices of enable_search by search strategy: 3
// per 1,000 calls for turbo and 4 for max and the agent strategies.
// Source checked 2026-12-21: https://help.aliyun.com/zh/model-studio/web-search
var AlibailianToolingDefaults = adaptor.ChannelToolConfig{
	Pricing: map[string]adaptor.ToolPricingConfig{
		"web_search_turbo": {UsdPerCall: 0.003 / float64(ratio.ExchangeRateRmb)},
		"web_search_max":   {UsdPerCall: 0.004 / float64(ratio.ExchangeRateRmb)},
		"web_search_agent": {UsdPerCall: 0.004 / float64(ratio.ExchangeRateRmb)},
	},
}

// nativeRate converts a CNY per-million input-unit price into billing ratios.
// It accepts the published amount and returns the existing float64 calculation,
// preserving established rounding for token and character fallback tariffs.
func nativeRate(amount float64) float64 { return amount * ratio.MilliTokensRmb }
