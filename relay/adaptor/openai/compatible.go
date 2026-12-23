package openai

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/ai360"
	"github.com/Laisky/one-api/relay/adaptor/alibailian"
	"github.com/Laisky/one-api/relay/adaptor/baichuan"
	"github.com/Laisky/one-api/relay/adaptor/baiduv2"
	"github.com/Laisky/one-api/relay/adaptor/deepseek"
	"github.com/Laisky/one-api/relay/adaptor/doubao"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/adaptor/groq"
	"github.com/Laisky/one-api/relay/adaptor/lingyiwanwu"
	"github.com/Laisky/one-api/relay/adaptor/minimax"
	"github.com/Laisky/one-api/relay/adaptor/mistral"
	"github.com/Laisky/one-api/relay/adaptor/moonshot"
	"github.com/Laisky/one-api/relay/adaptor/novita"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/adaptor/siliconflow"
	"github.com/Laisky/one-api/relay/adaptor/stepfun"
	"github.com/Laisky/one-api/relay/adaptor/togetherai"
	"github.com/Laisky/one-api/relay/adaptor/xai"
	"github.com/Laisky/one-api/relay/adaptor/xunfeiv2"
	"github.com/Laisky/one-api/relay/channeltype"
)

var CompatibleChannels = []int{
	channeltype.Azure,
	channeltype.AI360,
	channeltype.Moonshot,
	channeltype.Baichuan,
	channeltype.Minimax,
	channeltype.Doubao,
	channeltype.Mistral,
	channeltype.Groq,
	channeltype.LingYiWanWu,
	channeltype.StepFun,
	channeltype.DeepSeek,
	channeltype.TogetherAI,
	channeltype.Novita,
	channeltype.SiliconFlow,
	channeltype.XAI,
	channeltype.BaiduV2,
	channeltype.XunfeiV2,
}

// channelCatalog is what this adaptor publishes for one channel type.
type channelCatalog struct {
	name   string
	prices map[string]adaptor.ModelConfig
	models []string
}

// dedicatedChannelCatalogs holds the audited catalog of every channel type that has its
// own; the others inherit the shared OpenAI catalog.
var dedicatedChannelCatalogs = map[int]channelCatalog{
	channeltype.OpenAI: {"openai", nativeModelRatios, ModelList},
	// Azure inherits OpenAI's catalog except native-only IDs, so the embedded OpenAI
	// adaptor never sees a tariff Foundry did not publish.
	channeltype.Azure:                  {"azure", azureModelRatios, inheritedModelList},
	channeltype.AI360:                  {"360", ai360.ModelRatios, ai360.ModelList},
	channeltype.Moonshot:               {"moonshot", moonshot.ModelRatios, moonshot.ModelList},
	channeltype.Baichuan:               {"baichuan", baichuan.ModelRatios, baichuan.ModelList},
	channeltype.Minimax:                {"minimax", minimax.ModelRatios, minimax.ModelList},
	channeltype.Mistral:                {"mistralai", mistral.ModelRatios, mistral.ModelList},
	channeltype.Groq:                   {"groq", groq.ModelRatios, groq.ModelList},
	channeltype.LingYiWanWu:            {"lingyiwanwu", lingyiwanwu.ModelRatios, lingyiwanwu.ModelList},
	channeltype.StepFun:                {"stepfun", stepfun.ModelRatios, stepfun.ModelList},
	channeltype.DeepSeek:               {"deepseek", deepseek.ModelRatios, adaptor.GetModelListFromPricing(deepseek.ModelRatios)},
	channeltype.TogetherAI:             {"together.ai", togetherai.ModelRatios, togetherai.ModelList},
	channeltype.Doubao:                 {"doubao", doubao.ModelRatios, doubao.ModelList},
	channeltype.Novita:                 {"novita", novita.ModelRatios, novita.ModelList},
	channeltype.SiliconFlow:            {"siliconflow", siliconflow.ModelRatios, siliconflow.ModelList},
	channeltype.XAI:                    {"xai", xai.ModelRatios, xai.ModelList},
	channeltype.BaiduV2:                {"baiduv2", baiduv2.ModelRatios, baiduv2.ModelList},
	channeltype.XunfeiV2:               {"xunfeiv2", xunfeiv2.ModelRatios, xunfeiv2.ModelList},
	channeltype.OpenRouter:             {"openrouter", openrouter.ModelRatios, adaptor.GetModelListFromPricing(openrouter.ModelRatios)},
	channeltype.AliBailian:             {"alibailian", alibailian.ModelRatios, alibailian.ModelList},
	channeltype.GeminiOpenAICompatible: {"geminiv2", geminiOpenaiCompatible.ModelRatios, geminiOpenaiCompatible.ModelList},
}

// GetCompatibleChannelPricing returns the prices this adaptor bills on a channel type,
// so that a Doubao or MiniMax channel is never billed at OpenAI's or the default price.
// Parameters: channelType is a relay/channeltype value. Returns: the channel's own table
// or the shared fallback catalog. Only a native OpenAI channel gets the first-party
// dated schedules: an unset type, as an embedder or a catalog sweep has, is no evidence
// of OpenAI itself.
func GetCompatibleChannelPricing(channelType int) map[string]adaptor.ModelConfig {
	if catalog, ok := dedicatedChannelCatalogs[channelType]; ok {
		return catalog.prices
	}
	return sharedModelRatios
}

// inheritsSharedCatalog reports whether a channel type bills from the shared OpenAI
// catalog because it has none of its own: the generic compatible types and the legacy
// OpenAI resellers (API2D, CloseAI, ...). Parameters: channelType is a relay/channeltype
// value. Returns: false also for an unset type.
func inheritsSharedCatalog(channelType int) bool {
	_, dedicated := dedicatedChannelCatalogs[channelType]
	return channelType != channeltype.Unknown && !dedicated
}

// GetCompatibleChannelMeta returns the provider name and the model discovery list of a
// channel type. Parameters: channelType is a relay/channeltype value.
func GetCompatibleChannelMeta(channelType int) (string, []string) {
	if catalog, ok := dedicatedChannelCatalogs[channelType]; ok {
		return catalog.name, catalog.models
	}
	return "openai", sharedModelList
}
