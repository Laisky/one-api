package alibailian

import "github.com/Laisky/one-api/relay/adaptor"

// xingModels contains the documented Beijing workspace-only Xing API.
// https://help.aliyun.com/en/model-studio/xing-4-1-preview-by-xing
// https://help.aliyun.com/en/model-studio/xing
func xingModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		"Xing/Xing4.1-Preview": {
			Ratio: nativeRate(1.5), CompletionRatio: 4, CachedInputRatio: nativeRate(.03),
			ContextLength: 1_048_576, MaxOutputTokens: 131_072,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"tools", "json_mode", "reasoning"},
			Description:       "Xing4.1 Preview, Beijing-only, requires activated workspace-specific https://{WorkspaceId}.cn-beijing.maas.aliyuncs.com compatible endpoint. 1.5/0.03/6 CNY/M list input/cache/output. A limited-time input/output promotion is published without an expiry; use operator pricing for the actual promotion rather than assume a discounted cache rate. Hybrid thinking enabled by default, no native DashScope route or built-in web search.",
		},
	}
}
