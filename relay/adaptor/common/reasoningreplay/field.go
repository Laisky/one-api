// Package reasoningreplay decides in which message member a Chat Completions
// provider receives the reasoning of a replayed assistant message. Providers use
// different members for the same content, several refuse a member they do not
// know, and some refuse a message that carries two of them. The decision follows
// the base URL and the channel type, never the model name.
package reasoningreplay

import (
	"net/url"
	"strings"

	"github.com/Laisky/one-api/relay/channeltype"
)

// Field names the message member for replayed assistant reasoning.
type Field string

const (
	// FieldUnknown marks a destination without a documented member. The caller's
	// own member is kept; reasoning without one is sent as reasoning_content.
	FieldUnknown Field = ""
	// FieldReasoning is the "reasoning" member.
	FieldReasoning Field = "reasoning"
	// FieldReasoningContent is the "reasoning_content" member.
	FieldReasoningContent Field = "reasoning_content"
	// FieldNone marks a provider that has no member for it, so it is not sent.
	FieldNone Field = "none"
)

// hostFields lists provider hosts, including their subdomains. All documentation
// was read on 2026-12-22.
var hostFields = []struct {
	host  string
	field Field
}{
	// https://console.groq.com/docs/api-reference (closed schema: other members are a 400)
	{"groq.com", FieldReasoning},
	// https://inference-docs.cerebras.ai/api-reference/chat-completions (other members are a 400)
	{"cerebras.ai", FieldReasoning},
	// https://openrouter.ai/docs/guides/best-practices/reasoning-tokens
	{"openrouter.ai", FieldReasoning},
	// Cloudflare's own SDK sends it:
	// https://github.com/cloudflare/ai/tree/main/packages/workers-ai-provider
	{"api.cloudflare.com", FieldReasoning},
	// https://docs.fireworks.ai/api-reference/post-chatcompletions (closed schema)
	{"fireworks.ai", FieldReasoningContent},
	// https://docs.api.nvidia.com/nim/reference/moonshotai-kimi-k3-infer
	{"nvidia.com", FieldReasoningContent},
	// https://docs.x.ai/docs/api-reference
	{"x.ai", FieldReasoningContent},
	// https://api-docs.deepseek.com/guides/thinking_mode
	{"deepseek.com", FieldReasoningContent},
	// https://platform.kimi.ai/docs/guide/use-thinking-models
	{"moonshot.cn", FieldReasoningContent},
	{"moonshot.ai", FieldReasoningContent},
	// https://docs.bigmodel.cn/cn/guide/capabilities/thinking-mode
	{"bigmodel.cn", FieldReasoningContent},
	{"z.ai", FieldReasoningContent},
	// https://docs.siliconflow.com/en/userguide/guides/interleaved-thinking
	{"siliconflow.cn", FieldReasoningContent},
	{"siliconflow.com", FieldReasoningContent},
	// https://www.volcengine.com/docs/82379/1494384
	{"volces.com", FieldReasoningContent},
	// https://help.aliyun.com/zh/model-studio/qwen-api-via-openai-chat-completions
	{"aliyuncs.com", FieldReasoningContent},
	// https://api.deepinfra.com/openapi.json
	{"deepinfra.com", FieldReasoningContent},
	// https://docs.together.ai/docs/inference/chat/reasoning
	{"together.xyz", FieldReasoningContent},
	{"together.ai", FieldReasoningContent},
	// https://cloud.baidu.com/doc/qianfan-docs/s/6mkqjcw2w
	{"qianfan.baidubce.com", FieldReasoningContent},
	// OpenAI documents no member and refuses unknown ones.
	{"openai.com", FieldNone},
}

// channelFields lists channel types whose base URL can be a relay or a private
// address, which still speaks the protocol of the provider.
var channelFields = map[int]Field{
	channeltype.Groq:        FieldReasoning,
	channeltype.Cerebras:    FieldReasoning,
	channeltype.OpenRouter:  FieldReasoning,
	channeltype.Cloudflare:  FieldReasoning,
	channeltype.Fireworks:   FieldReasoningContent,
	channeltype.NVIDIA:      FieldReasoningContent,
	channeltype.XAI:         FieldReasoningContent,
	channeltype.DeepSeek:    FieldReasoningContent,
	channeltype.Moonshot:    FieldReasoningContent,
	channeltype.Minimax:     FieldReasoningContent,
	channeltype.Zhipu:       FieldReasoningContent,
	channeltype.Zai:         FieldReasoningContent,
	channeltype.SiliconFlow: FieldReasoningContent,
	channeltype.Doubao:      FieldReasoningContent,
	channeltype.AliBailian:  FieldReasoningContent,
	channeltype.DeepInfra:   FieldReasoningContent,
	channeltype.TogetherAI:  FieldReasoningContent,
	channeltype.BaiduV2:     FieldReasoningContent,
}

// FieldFor returns the member for one destination. A provider host decides before
// the channel type, because a generic channel can point to any provider.
// Parameters: channelType is the channel type and baseURL its upstream address.
// Returns: the documented member, FieldNone, or FieldUnknown.
func FieldFor(channelType int, baseURL string) Field {
	host := hostname(baseURL)
	for _, known := range hostFields {
		if host == known.host || strings.HasSuffix(host, "."+known.host) {
			return known.field
		}
	}
	return channelFields[channelType]
}

// hostname returns the lowercase host of an upstream address. Parameters: raw is
// the address, with or without a scheme. Returns: the host without port, or "".
func hostname(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "" // an unusable address names no provider; the request itself reports it
	}
	return strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
}
