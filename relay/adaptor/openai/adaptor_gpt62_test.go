package openai

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGPT62CatalogAndReasoning verifies public discovery and the published effort
// contract without inventing native Pro IDs or snapshots. Parameter t asserts.
func TestGPT62CatalogAndReasoning(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.3-astra"} {
		require.Contains(t, (&Adaptor{ChannelType: channeltype.OpenAI}).GetModelList(), name)
		require.NotContains(t, InheritedModelList(), name)
		cfg := ModelRatios[name]
		require.EqualValues(t, 1_050_000, cfg.ContextLength)
		require.EqualValues(t, 128_000, cfg.MaxOutputTokens)
		require.Contains(t, cfg.Description, "922,000")
		require.Equal(t, []string{"text", "image"}, cfg.InputModalities)
		require.Equal(t, []string{"text"}, cfg.OutputModalities)
		require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, cfg.SupportedReasoningEfforts)
		require.Equal(t, "medium", cfg.DefaultReasoningEffort)
		for _, effort := range cfg.SupportedReasoningEfforts {
			requested := " " + strings.ToUpper(effort) + " "
			require.Equal(t, effort, *normalizeReasoningEffortForModel(name, &requested))
			require.False(t, modelSupportsSampling(name, &requested))
		}
		for _, effort := range []string{"none", "minimal", "ultra"} {
			require.False(t, isReasoningEffortAllowedForModel(name, effort))
			require.Equal(t, "medium", *normalizeReasoningEffortForModel(name, &effort))
		}
		for _, suffix := range []string{"-pro", "-2026-11-17", "-latest", "-ultrafast"} {
			require.NotContains(t, ModelRatios, name+suffix)
		}
		require.True(t, ImplicitPromptCacheWrites(channeltype.OpenAI, name))
	}
	// Earlier configured models retain their own rates and reasoning contracts.
	require.Contains(t, ModelRatios["gpt-6-sol"].SupportedReasoningEfforts, "none")
	require.Contains(t, ModelRatios, "gpt-6.1-sol")
}

// TestGPT62ResponsesConversion exercises tool routing and Standard-tier pinning
// from Chat and Claude ingress. Parameter t asserts; nothing is returned.
func TestGPT62ResponsesConversion(t *testing.T) {
	for _, name := range []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.3-astra"} {
		for _, mode := range []int{relaymode.ChatCompletions, relaymode.ClaudeMessages} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			info := &meta.Meta{ChannelType: channeltype.OpenAI, ActualModelName: name,
				OriginModelName: "customer-alias", Mode: mode, BaseURL: "https://api.openai.com"}
			meta.Set2Context(c, info)
			temp, topP, effort := .3, .9, "xhigh"
			request := &model.GeneralOpenAIRequest{
				Model: name, MaxTokens: 1024, ReasoningEffort: &effort, Temperature: &temp, TopP: &topP,
				Messages: []model.Message{
					{Role: "system", Content: "Review only the supplied patch."},
					{Role: "user", Content: "Explain this change."},
				},
				Tools: []model.Tool{{Type: "web_search"}},
			}
			provider := &Adaptor{ChannelType: channeltype.OpenAI}
			converted, err := provider.ConvertRequest(c, mode, request)
			require.NoError(t, err)
			wire, err := json.Marshal(converted)
			require.NoError(t, err)
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(wire, &payload))
			require.JSONEq(t, `"`+name+`"`, string(payload["model"]))
			require.JSONEq(t, `"default"`, string(payload["service_tier"]))
			require.JSONEq(t, `"Review only the supplied patch."`, string(payload["instructions"]))
			require.Contains(t, string(payload["reasoning"]), `"effort":"xhigh"`)
			require.Contains(t, string(payload["tools"]), "web_search")
			require.NotContains(t, payload, "temperature")
			require.NotContains(t, payload, "top_p")
			url, err := provider.GetRequestURL(info)
			require.NoError(t, err)
			require.Equal(t, "https://api.openai.com/v1/responses", url)
		}
	}
}

// TestGPT62NativeResponsesSampling verifies catalog-driven serialization removes
// unsupported log probabilities while preserving useful includes. Parameter t asserts.
func TestGPT62NativeResponsesSampling(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.3-astra"} {
		var request ResponseAPIRequest
		require.NoError(t, json.Unmarshal([]byte(`{
			"model":"`+name+`", "input":"hello", "reasoning":{"effort":"max"},
			"temperature":0, "top_p":0.9,
			"include":["message.output_text.logprobs","reasoning.encrypted_content"]
		}`), &request))
		wire, err := json.Marshal(request)
		require.NoError(t, err)
		var payload map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(wire, &payload))
		require.NotContains(t, payload, "temperature")
		require.NotContains(t, payload, "top_p")
		require.JSONEq(t, `{"effort":"max"}`, string(payload["reasoning"]))
		require.JSONEq(t, `["reasoning.encrypted_content"]`, string(payload["include"]))
		require.NotNil(t, request.Temperature, "serialization must preserve the caller's value")
		require.Len(t, request.Include, 2)
	}
}

// TestAstra63ChatAudioRefused checks the converted Chat path cannot silently
// drop or forward audio on the initial text/image-only native tariff.
func TestAstra63ChatAudioRefused(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	meta.Set2Context(ctx, &meta.Meta{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-6.3-astra",
		OriginModelName: "customer-alias", Mode: relaymode.ChatCompletions, BaseURL: "https://api.openai.com"})
	var request model.GeneralOpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"customer-alias","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`), &request))
	converted, err := (&Adaptor{ChannelType: channeltype.OpenAI}).ConvertRequest(ctx, relaymode.ChatCompletions, &request)
	require.ErrorContains(t, err, "input_audio")
	require.Nil(t, converted)
}

// TestAstra63SharedDiscoveryKeepsLegacyTariffs verifies the new model's native
// tariff cannot be supplied by generic suggestions or the global contributor.
func TestAstra63SharedDiscoveryKeepsLegacyTariffs(t *testing.T) {
	for _, channel := range []int{channeltype.OpenAICompatible, channeltype.Custom} {
		provider := &Adaptor{ChannelType: channel}
		require.NotContains(t, provider.GetDefaultModelPricing(), gpt63Astra)
		require.NotContains(t, provider.GetModelList(), gpt63Astra)
		_, catalog := GetCompatibleChannelMeta(channel)
		require.NotContains(t, catalog, gpt63Astra)
		require.Contains(t, provider.GetModelList(), "gpt-6.2-astra")
		require.True(t, provider.RequiresOperatorTariff(" GPT-6.3-ASTRA "))
		require.False(t, provider.RequiresOperatorTariff("gpt-6.2-astra"))
	}
	provider := &Adaptor{ChannelType: channeltype.OpenAI}
	require.Contains(t, provider.GetModelList(), gpt63Astra)
	require.False(t, provider.RequiresOperatorTariff(gpt63Astra))
	require.NotContains(t, provider.GetGlobalFallbackModelPricing(), gpt63Astra)
	require.Contains(t, provider.GetGlobalFallbackModelPricing(), "gpt-6.2-astra")
}
