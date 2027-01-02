package baiduv2

import "github.com/Laisky/one-api/relay/adaptor"

// minimaxModels returns Qianfan's independent MiniMax catalog.
// Sources checked 2027-01-02:
// https://cloud.baidu.com/doc/qianfan/s/rmh4stp0j
// https://cloud.baidu.com/doc/qianfan/s/wmh4sv6ya
func minimaxModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		"minimax-m4": {
			Ratio: nativeRate(5), CompletionRatio: 4, CachedInputRatio: nativeRate(.3),
			ContextLength: 1000000, MaxOutputTokens: 262144,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"reasoning"}, SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			Description: "MiniMax-M4 on Qianfan v2; exact lowercase API ID, Standard CNY 5 input, 0.3 cached input and 20 output per million. Direct MiniMax native controls are not inferred.",
		},
	}
}
