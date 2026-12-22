package openai

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGPT6CyberResponsesConversion exercises the provider request produced from
// Chat and Claude input. Parameter t reports assertions; nothing is returned.
func TestGPT6CyberResponsesConversion(t *testing.T) {
	for _, mode := range []int{relaymode.ChatCompletions, relaymode.ClaudeMessages} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := &meta.Meta{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-6-cyber",
			OriginModelName: "security-alias", Mode: mode, BaseURL: "https://api.openai.com"}
		meta.Set2Context(c, info)
		request := &model.GeneralOpenAIRequest{
			Model: "gpt-6-cyber", MaxTokens: 512,
			Messages: []model.Message{
				{Role: "system", Content: "Review only the supplied patch."},
				{Role: "user", Content: "Explain this authorization check."},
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
		require.Equal(t, `"gpt-6-cyber"`, string(payload["model"]))
		require.Equal(t, `"default"`, string(payload["service_tier"]))
		require.Equal(t, `"Review only the supplied patch."`, string(payload["instructions"]))
		require.Contains(t, string(payload["tools"]), "web_search")
		url, err := provider.GetRequestURL(info)
		require.NoError(t, err)
		require.Equal(t, "https://api.openai.com/v1/responses", url)
	}
}

// convertChatServiceTier converts a Chat request with the given service_tier, nil
// to omit it, through the production adaptor. Parameters: t is the test and channel
// and actual identify the upstream. Returns: the service_tier of the provider
// request, nil when absent, or the conversion error.
func convertChatServiceTier(t *testing.T, channel int, actual string, tier *string) (*string, error) {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &meta.Meta{ChannelType: channel, ActualModelName: actual, Mode: relaymode.ChatCompletions, BaseURL: "https://api.openai.com"}
	meta.Set2Context(c, info)
	converted, err := (&Adaptor{ChannelType: channel}).ConvertRequest(c, relaymode.ChatCompletions, &model.GeneralOpenAIRequest{
		Model: actual, ServiceTier: tier, Messages: []model.Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		return nil, err
	}
	wire, err := json.Marshal(converted)
	require.NoError(t, err)
	var payload struct {
		ServiceTier *string `json:"service_tier"`
	}
	require.NoError(t, json.Unmarshal(wire, &payload))
	return payload.ServiceTier, nil
}

// TestCyberStandardTier refuses the processing tiers OpenAI does not sell for its
// Cyber models, and states Standard for a request that leaves the choice open.
// Parameter t reports assertions; nothing is returned.
func TestCyberStandardTier(t *testing.T) {
	for _, name := range []string{"gpt-6-cyber", "gpt-6.2-cyber"} {
		for _, tier := range []string{"fast", "priority", "flex", "ultrafast", "scale"} {
			_, err := convertChatServiceTier(t, channeltype.OpenAI, name, &tier)
			require.ErrorContains(t, err, "no price for model "+name, tier)
			require.True(t, adaptor.IsUnbillableRequestControl(err), tier)
		}
		auto, standard := "auto", "default"
		for _, tier := range []*string{nil, &auto, &standard} {
			sent, err := convertChatServiceTier(t, channeltype.OpenAI, name, tier)
			require.NoError(t, err)
			require.Equal(t, &standard, sent)
		}
		// Unverified compatible deployments keep their own tiers.
		for _, tier := range []string{"fast", "flex", "ultrafast"} {
			sent, err := convertChatServiceTier(t, channeltype.OpenAICompatible, name, &tier)
			require.NoError(t, err)
			require.Equal(t, &tier, sent)
		}
	}
}
