package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestChatOmittedMaxTokensUsesModelCappedDefault relays Chat Completions
// requests without an output limit and proves the upstream payload carries
// min(model maximum output, DEFAULT_MAX_TOKEN): a channel whose model publishes
// a smaller maximum gets that maximum instead of a limit the upstream rejects,
// a larger maximum keeps DEFAULT_MAX_TOKEN, and a client limit is forwarded.
func TestChatOmittedMaxTokensUsesModelCappedDefault(t *testing.T) {
	const balance = int64(1_000_000)
	cases := []struct {
		name      string
		channel   int
		model     string
		modelMax  int32
		bodyLimit string
		limitKey  string
		want      int
	}{
		{name: "claude_model_max_below_default", channel: channeltype.Anthropic, model: "claude-opus-5-5", modelMax: 1000, limitKey: "max_tokens", want: 1000},
		{name: "claude_model_max_above_default", channel: channeltype.Anthropic, model: "claude-opus-5-5", modelMax: 64000, limitKey: "max_tokens", want: config.DefaultMaxToken},
		{name: "claude_client_limit_kept", channel: channeltype.Anthropic, model: "claude-opus-5-5", modelMax: 1000, bodyLimit: `,"max_tokens":300`, limitKey: "max_tokens", want: 300},
		{name: "openai_responses_model_max_below_default", channel: channeltype.OpenAI, model: "gpt-4o", modelMax: 1000, limitKey: "max_output_tokens", want: 1000},
		{name: "openai_responses_model_max_above_default", channel: channeltype.OpenAI, model: "gpt-4o", modelMax: 64000, limitKey: "max_output_tokens", want: config.DefaultMaxToken},
		{name: "chat_compatible_model_max_below_default", channel: channeltype.OpenAICompatible, model: "gpt-4o", modelMax: 1000, limitKey: "max_completion_tokens", want: 1000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			provider, observed, calls := codexFallbackProvider(t, tc.channel, false)
			body := fmt.Sprintf(`{"model":"alias","messages":[{"role":"user","content":"Write the whole patch."}]%s}`, tc.bodyLimit)
			c, recorder, requestID := protocolContext(t, tc.channel, tc.model, "/v1/chat/completions", body, provider.URL, balance, 1, false,
				&model.ModelConfigLocal{Ratio: 1, CompletionRatio: 2, MaxTokens: tc.modelMax})
			responseNamespaceCleanLedger(t, requestID)
			require.Nil(t, RelayTextHelper(c))
			drainCriticalTasks(t)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.EqualValues(t, 1, calls.Load())
			got := <-observed
			require.NoError(t, got.Err)

			var upstream map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(got.Body, &upstream))
			var limit int
			require.NoError(t, json.Unmarshal(upstream[tc.limitKey], &limit), "upstream body lacks %s: %s", tc.limitKey, got.Body)
			require.Equal(t, tc.want, limit)
		})
	}
}
