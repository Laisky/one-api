package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestStreamUsageIsRequested proves that the gateway asks for the usage of a stream
// that it converts itself. A provider that reports usage only on request then gives an
// exact charge, whichever API the client called: 1,000 input tokens at 1 and 100 output
// tokens at 2, although the visible answer is one word.
func TestStreamUsageIsRequested(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		channel     int
		// chatOnly marks a provider without a legacy completions endpoint.
		chatOnly bool
	}{
		{"moonshot", "kimi-k3", channeltype.Moonshot, false},
		{"groq", "qwen/qwen3-32b", channeltype.Groq, false},
		{"xai", "grok-4-fast-reasoning", channeltype.XAI, false},
		{"nvidia", "fixture-model", channeltype.NVIDIA, false},
		{"cloudflare", "@cf/zai-org/glm-4.7-flash", channeltype.Cloudflare, false},
		{"openrouter", "fixture-model", channeltype.OpenRouter, false},
		{"together", "fixture-model", channeltype.TogetherAI, false},
		{"siliconflow", "fixture-model", channeltype.SiliconFlow, false},
		{"doubao", "fixture-model", channeltype.Doubao, true},
		{"baidu", "fixture-model", channeltype.BaiduV2, true},
		{"bailian", "fixture-model", channeltype.AliBailian, true},
		{"minimax", "fixture-model", channeltype.Minimax, true},
		{"stepfun", "fixture-model", channeltype.StepFun, false},
		{"generic", "fixture-model", channeltype.OpenAICompatible, false},
	} {
		for _, protocol := range []string{"chat", "completions", "responses", "claude"} {
			if protocol == "completions" && tc.chatOnly {
				continue
			}
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				got := runUsageLedger(t, usageLedgerCase{channel: tc.channel, model: tc.model, protocol: protocol, stream: true, usageOnRequest: true,
					chatUsage: `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`, responsesUsage: `{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}`,
					answer: "hi", local: usageLedgerPrices()})
				require.Equal(t, 1000, got.log.PromptTokens, got.sent)
				require.Equal(t, 100, got.log.CompletionTokens)
				require.EqualValues(t, 1200, got.charge)
				require.NotContains(t, got.log.Metadata, "billing_estimated")
				if protocol == "claude" || protocol == "responses" {
					require.Contains(t, got.body, `"output_tokens":100`, "the client sees the provider's count")
				}
			})
		}
	}
}

// TestStreamUsageRequestStaysWithinTheProviderSchema proves that nobody receives the
// option without documenting it, that a buffered request never carries it, and that
// ENFORCE_INCLUDE_USAGE=false leaves the choice to the client.
func TestStreamUsageRequestStaysWithinTheProviderSchema(t *testing.T) {
	const usage = `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`
	for _, tc := range []struct {
		name, model string
		channel     int
		stream, off bool
	}{
		{"mistral", "mistral-large-latest", channeltype.Mistral, true, false},
		{"cerebras", "gpt-oss-120b", channeltype.Cerebras, true, false},
		{"buffered", "kimi-k3", channeltype.Moonshot, false, false},
		{"not_enforced", "kimi-k3", channeltype.Moonshot, true, true},
		{"not_enforced_generic", "fixture-model", channeltype.SiliconFlow, true, true},
	} {
		for _, protocol := range []string{"chat", "claude"} {
			t.Run(fmt.Sprintf("%s/%s", tc.name, protocol), func(t *testing.T) {
				if tc.off {
					previous := config.EnforceIncludeUsage
					config.EnforceIncludeUsage = false
					t.Cleanup(func() { config.EnforceIncludeUsage = previous })
				}
				got := runUsageLedger(t, usageLedgerCase{channel: tc.channel, model: tc.model, protocol: protocol, stream: tc.stream,
					chatUsage: usage, answer: "hi", local: usageLedgerPrices()})
				require.NotContains(t, got.sent, "stream_options")
				require.EqualValues(t, 1200, got.charge)
			})
		}
	}
}
