package alibailian

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// stepfunModels returns independently owned stepfun defaults for alibailian.
// It takes no arguments and returns the complete family catalog.
// Source: https://help.aliyun.com/zh/model-studio/model-pricing
func stepfunModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		// https://help.aliyun.com/zh/model-studio/step-5
		"stepfun/step-5": {
			Ratio: nativeRate(7), CompletionRatio: 20.0 / 7.0, CachedInputRatio: nativeRate(.7),
			ContextLength: 1_048_576, MaxOutputTokens: 65_536,
			InputModalities: []string{"text", "image", "video"}, OutputModalities: []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
			SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			Description:                 "StepFun Step 5 Beijing supplier deployment on Model Studio OpenAI-compatible API, CNY 7 input, 0.7 cache hit and 20 output per million tokens. Fixed-on thinking; no provider web search. Native DashScope transport is not documented.",
		},
		"stepfun/step-3.7-flash": {
			Ratio:           nativeRate(1.35),
			CompletionRatio: 6,
			Description:     "stepfun/step-3.7-flash on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"stepfun/step-5-preview": {
			Ratio:           nativeRate(7),
			CompletionRatio: 20.0 / 7.0,
			Description:     "stepfun/step-5-preview on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
	}
}
