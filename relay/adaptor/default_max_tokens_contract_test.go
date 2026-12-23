package adaptor_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/relay/adaptor/ali"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	awsclaude "github.com/Laisky/one-api/relay/adaptor/aws/claude"
	awscohere "github.com/Laisky/one-api/relay/adaptor/aws/cohere"
	awsdeepseek "github.com/Laisky/one-api/relay/adaptor/aws/deepseek"
	awsllama3 "github.com/Laisky/one-api/relay/adaptor/aws/llama3"
	awsmistral "github.com/Laisky/one-api/relay/adaptor/aws/mistral"
	awsopenai "github.com/Laisky/one-api/relay/adaptor/aws/openai"
	awsqwen "github.com/Laisky/one-api/relay/adaptor/aws/qwen"
	awswriter "github.com/Laisky/one-api/relay/adaptor/aws/writer"
	"github.com/Laisky/one-api/relay/adaptor/baidu"
	"github.com/Laisky/one-api/relay/adaptor/cloudflare"
	"github.com/Laisky/one-api/relay/adaptor/cohere"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/ollama"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/replicate"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// defaultMaxTokensConverters lists every converter that fills an output limit
// when the client set none. Each entry converts req and returns the limit the
// upstream payload carries.
var defaultMaxTokensConverters = map[string]func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int{
	"anthropic": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := anthropic.ConvertRequest(defaultMaxTokensContext(), req)
		require.NoError(t, err)
		return converted.MaxTokens
	},
	"aws_claude": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := (&awsclaude.Adaptor{}).ConvertRequest(defaultMaxTokensContext(), relaymode.ChatCompletions, &req)
		require.NoError(t, err)
		claudeRequest, ok := converted.(*anthropic.Request)
		require.True(t, ok, "unexpected converted type %T", converted)
		return claudeRequest.MaxTokens
	},
	"openai": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := (&openai.Adaptor{}).ConvertRequest(defaultMaxTokensContext(), relaymode.ChatCompletions, &req)
		require.NoError(t, err)
		chatRequest, ok := converted.(*relaymodel.GeneralOpenAIRequest)
		require.True(t, ok, "unexpected converted type %T", converted)
		require.NotNil(t, chatRequest.MaxCompletionTokens)
		return *chatRequest.MaxCompletionTokens
	},
	"replicate": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := (&replicate.Adaptor{}).ConvertRequest(defaultMaxTokensContext(), relaymode.ChatCompletions, &req)
		require.NoError(t, err)
		chatRequest, ok := converted.(replicate.ReplicateChatRequest)
		require.True(t, ok, "unexpected converted type %T", converted)
		return chatRequest.Input.MaxTokens
	},
	"gemini": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := gemini.ConvertNativeRequestChecked(defaultMaxTokensContext(), req)
		require.NoError(t, err)
		return converted.GenerationConfig.MaxOutputTokens
	},
	"cohere": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := cohere.ConvertRequest(req)
		require.NoError(t, err)
		return converted.MaxTokens
	},
	"cloudflare_chat": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return cloudflareConvertedMaxTokens(t, relaymode.ChatCompletions, req)
	},
	"cloudflare_completions": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return cloudflareConvertedMaxTokens(t, relaymode.Completions, req)
	},
	"ali": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := ali.ConvertRequest(req)
		require.NoError(t, err)
		return converted.Parameters.MaxTokens
	},
	"baidu": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := baidu.ConvertRequest(req)
		require.NoError(t, err)
		return converted.MaxOutputTokens
	},
	"ollama": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		converted, err := ollama.ConvertRequest(req)
		require.NoError(t, err)
		return converted.Options.NumPredict
	},
	"aws_llama3": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return awsllama3.ConvertRequest(req).MaxTokens
	},
	"aws_mistral": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return awsmistral.ConvertRequest(req).MaxTokens
	},
	"aws_openai": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return awsopenai.ConvertRequest(req).MaxTokens
	},
	"aws_cohere": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return awscohere.ConvertRequest(req).MaxTokens
	},
	"aws_deepseek": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return awsdeepseek.ConvertRequest(req).MaxTokens
	},
	"aws_qwen": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return awsqwen.ConvertRequest(req).MaxTokens
	},
	"aws_writer": func(t *testing.T, req relaymodel.GeneralOpenAIRequest) int {
		return awswriter.ConvertRequest(req).MaxTokens
	},
}

// cloudflareConvertedMaxTokens converts req through the production Cloudflare
// dispatch, Adaptor.ConvertRequest, for relayMode and returns the max_tokens
// the upstream Chat Completions payload carries. Parameters: t fails the test
// on conversion errors, relayMode selects Chat or legacy Completions and req is
// the canonical request. Returns the serialized output limit.
func cloudflareConvertedMaxTokens(t *testing.T, relayMode int, req relaymodel.GeneralOpenAIRequest) int {
	converted, err := (&cloudflare.Adaptor{}).ConvertRequest(defaultMaxTokensContext(), relayMode, &req)
	require.NoError(t, err)
	chatRequest, ok := converted.(*relaymodel.GeneralOpenAIRequest)
	require.True(t, ok, "unexpected converted type %T", converted)
	return chatRequest.MaxTokens
}

// defaultMaxTokensContext returns a minimal gin context for converters that
// read request metadata from it.
func defaultMaxTokensContext() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	return c
}

// TestConvertersSendResolvedDefaultMaxTokens pins one output-limit policy for
// every converter: when the client sets no limit, the upstream payload carries
// the gateway-resolved min(model maximum output, DEFAULT_MAX_TOKEN), an
// unresolved request falls back to DEFAULT_MAX_TOKEN, and a client limit is
// never replaced.
func TestConvertersSendResolvedDefaultMaxTokens(t *testing.T) {
	const resolved = 777
	require.NotEqual(t, resolved, config.DefaultMaxToken)
	messages := []relaymodel.Message{{Role: "user", Content: "hello"}}
	for name, convert := range defaultMaxTokensConverters {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, resolved, convert(t, relaymodel.GeneralOpenAIRequest{
				Model: "test-model", Messages: messages, Prompt: "hello", DefaultMaxTokens: resolved,
			}), "a resolved default must reach the upstream payload")
			require.Equal(t, config.DefaultMaxToken, convert(t, relaymodel.GeneralOpenAIRequest{
				Model: "test-model", Messages: messages, Prompt: "hello",
			}), "an unresolved request keeps DEFAULT_MAX_TOKEN")
			require.Equal(t, 321, convert(t, relaymodel.GeneralOpenAIRequest{
				Model: "test-model", Messages: messages, Prompt: "hello", MaxTokens: 321, DefaultMaxTokens: resolved,
			}), "a client limit is never replaced")
		})
	}
}
