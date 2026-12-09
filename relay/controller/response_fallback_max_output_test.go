package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestResponseFallbackClaudeMaxOutputDefault pins when a Claude-lowered
// fallback request gets a default output limit and its value: only when the
// client set no limit, only for Claude targets, the gateway-wide
// min(model maximum output, DEFAULT_MAX_TOKEN) with the channel config read
// before the catalog, and never past the context window left after the prompt.
func TestResponseFallbackClaudeMaxOutputDefault(t *testing.T) {
	t.Parallel()
	claude := &metalib.Meta{APIType: apitype.Anthropic, ChannelType: channeltype.Anthropic, ActualModelName: "claude-opus-5-5"}
	provider := &anthropic.Adaptor{}
	limit := 64
	const smallChannelLimit = 32
	cases := []struct {
		name    string
		meta    *metalib.Meta
		request *openai.ResponseAPIRequest
		chat    *relaymodel.GeneralOpenAIRequest
		configs map[string]model.ModelConfigLocal
		prompt  int
		want    int
	}{
		{name: "catalog_maximum_capped", meta: claude, request: &openai.ResponseAPIRequest{}, chat: &relaymodel.GeneralOpenAIRequest{}, prompt: 1000, want: min(128000, config.DefaultMaxToken)},
		{name: "client_limit_kept", meta: claude, request: &openai.ResponseAPIRequest{MaxOutputTokens: &limit}, chat: &relaymodel.GeneralOpenAIRequest{MaxTokens: 64}, prompt: 1000, want: 0},
		{name: "chat_limit_kept", meta: claude, request: &openai.ResponseAPIRequest{}, chat: &relaymodel.GeneralOpenAIRequest{MaxTokens: 512}, prompt: 1000, want: 0},
		{name: "channel_config_below_default", meta: claude, request: &openai.ResponseAPIRequest{}, chat: &relaymodel.GeneralOpenAIRequest{},
			configs: map[string]model.ModelConfigLocal{"claude-opus-5-5": {Ratio: 1, MaxTokens: smallChannelLimit}}, prompt: 1000, want: min(smallChannelLimit, config.DefaultMaxToken)},
		{name: "channel_config_above_default", meta: claude, request: &openai.ResponseAPIRequest{}, chat: &relaymodel.GeneralOpenAIRequest{},
			configs: map[string]model.ModelConfigLocal{"claude-opus-5-5": {Ratio: 1, ContextLength: 200000, MaxTokens: 64000}}, prompt: 1000, want: min(64000, config.DefaultMaxToken)},
		{name: "context_window_cap", meta: claude, request: &openai.ResponseAPIRequest{}, chat: &relaymodel.GeneralOpenAIRequest{},
			configs: map[string]model.ModelConfigLocal{"claude-opus-5-5": {Ratio: 1, ContextLength: 200000, MaxTokens: 64000}}, prompt: 200000 - 100, want: min(100, config.DefaultMaxToken)},
		{name: "context_window_full", meta: claude, request: &openai.ResponseAPIRequest{}, chat: &relaymodel.GeneralOpenAIRequest{},
			configs: map[string]model.ModelConfigLocal{"claude-opus-5-5": {Ratio: 1, ContextLength: 200000, MaxTokens: 64000}}, prompt: 200000, want: 0},
		{name: "unknown_model_gets_default", meta: &metalib.Meta{APIType: apitype.Anthropic, ActualModelName: "claude-unlisted"}, request: &openai.ResponseAPIRequest{}, chat: &relaymodel.GeneralOpenAIRequest{}, prompt: 10, want: config.DefaultMaxToken},
		{name: "chat_upstream_untouched", meta: &metalib.Meta{APIType: apitype.OpenAI, ChannelType: channeltype.OpenAICompatible, ActualModelName: "claude-opus-5-5"},
			request: &openai.ResponseAPIRequest{}, chat: &relaymodel.GeneralOpenAIRequest{}, prompt: 10, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, responseFallbackClaudeMaxOutput(tc.meta, tc.request, tc.chat, tc.configs, provider, tc.prompt))
		})
	}
}

// TestResponseFallbackClaudeMaxOutputHTTP relays a Responses request without
// max_output_tokens (as Codex sends) to an Anthropic channel. Claude requires
// max_tokens, so the upstream request must carry the gateway-wide
// min(model maximum output, DEFAULT_MAX_TOKEN) rather than the model maximum
// (claude-opus-5-5 publishes 128K), and the quota hold must cover that ceiling
// at the completion price: the gateway may not ask for output it has not
// funded.
func TestResponseFallbackClaudeMaxOutputHTTP(t *testing.T) {
	const balance = int64(1_000_000)
	const completionRatio = 2
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			provider, observed, calls := codexFallbackProvider(t, channeltype.Anthropic, stream)
			body := fmt.Sprintf(`{"model":"alias","stream":%t,"input":"Write the whole patch."}`, stream)
			c, recorder, requestID := protocolContext(t, channeltype.Anthropic, "claude-opus-5-5", "/v1/responses", body, provider.URL, balance, 1, false, &model.ModelConfigLocal{Ratio: 1, CompletionRatio: completionRatio})
			responseNamespaceCleanLedger(t, requestID)
			require.Nil(t, RelayResponseAPIHelper(c))
			drainCriticalTasks(t)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.EqualValues(t, 1, calls.Load())
			got := <-observed
			require.NoError(t, got.Err)

			var upstream struct {
				MaxTokens int `json:"max_tokens"`
			}
			require.NoError(t, json.Unmarshal(got.Body, &upstream))
			require.Equal(t, min(128000, config.DefaultMaxToken), upstream.MaxTokens,
				"an omitted max_output_tokens sends min(model maximum, DEFAULT_MAX_TOKEN) to Claude")
			held := c.GetInt64(ctxkey.PreConsumedQuotaAmount)
			require.GreaterOrEqual(t, held, int64(upstream.MaxTokens)*completionRatio,
				"the quota hold must cover the output ceiling sent upstream")
		})
	}
}
