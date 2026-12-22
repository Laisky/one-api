package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/groq"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// sentTools returns the tools array of a provider request. Parameters: t fails on
// invalid JSON and sent is the body. Returns: the raw array.
func sentTools(t *testing.T, sent string) string {
	t.Helper()
	var wire struct {
		Tools json.RawMessage `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(sent), &wire), sent)
	return string(wire.Tools)
}

// TestHostedToolSettingsReachChatProvider proves that a provider's own tool settings
// survive the gateway's typed request, which a model mapping makes necessary.
func TestHostedToolSettingsReachChatProvider(t *testing.T) {
	for name, tc := range map[string]struct {
		channel int
		tools   string
	}{
		"zhipu":      {channeltype.Zhipu, `[{"type":"web_search","web_search":{"enable":true,"search_engine":"search_std","search_domain_filter":"example.com"}}]`},
		"openrouter": {channeltype.OpenRouter, `[{"type":"openrouter:web_search","parameters":{"max_uses":2,"engine":"exa"}},{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`},
		"moonshot":   {channeltype.Moonshot, `[{"type":"builtin_function","function":{"name":"$web_search"}}]`},
		"compatible": {channeltype.OpenAICompatible, `[{"type":"vendor_tool","depth":{"levels":[1,2]}}]`},
	} {
		t.Run(name, func(t *testing.T) {
			options := chatToolOptions(tc.channel, `,"tools":`+tc.tools, false)
			options.Body = strings.Replace(options.Body, `"model":"`+options.Model+`"`, `"model":"alias"`, 1)
			options.Unmapped = false
			options.Response, _ = chatToolAnswer("", `,"cost":0.0001`)
			if tc.channel == channeltype.Moonshot {
				options.Tooling = chatToolPrices(map[string]int64{"$web_search": 700}) // refused without a price
			}
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.JSONEq(t, tc.tools, sentTools(t, run.Sent))
		})
	}
}

// TestConvertedSearchOnOpenRouter proves that a web search declared by a Claude caller
// becomes OpenRouter's server tool with the caller's settings, whose max_uses the
// provider enforces.
func TestConvertedSearchOnOpenRouter(t *testing.T) {
	for name, tc := range map[string]struct {
		path, tools, want string
		charge            int64
	}{
		"claude": {path: "/v1/messages",
			tools:  `[{"type":"web_search_20250305","name":"web_search","max_uses":4,"allowed_domains":["example.com"],"user_location":{"type":"approximate","country":"US"}}]`,
			want:   `[{"type":"openrouter:web_search","parameters":{"max_uses":4,"allowed_domains":["example.com"],"user_location":{"type":"approximate","country":"US"}}}]`,
			charge: 4 * 7500},
		"claude_blocked": {path: "/v1/messages",
			tools:  `[{"type":"web_search_20250305","name":"web_search","blocked_domains":["example.com"]}]`,
			want:   `[{"type":"openrouter:web_search","parameters":{"excluded_domains":["example.com"]}}]`,
			charge: 30 * 7500},
	} {
		t.Run(name, func(t *testing.T) {
			options := chatToolOptions(channeltype.OpenRouter, "", false)
			options.Path, options.Unmapped, options.Body = tc.path, false, hostedHTTPBody(tc.path, tc.tools, false)
			options.Response, _ = chatToolAnswer("", `,"cost":0.05`)
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.JSONEq(t, tc.want, sentTools(t, run.Sent))
			require.EqualValues(t, 25_000, run.Charge, "the reported cost includes the searches")

			options.Response, _ = chatToolAnswer("", "")
			run = runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.Equal(t, chatToolTokens+tc.charge, run.Charge)
			require.Equal(t, []string{"openrouter:web_search: tool_uses_not_reported"}, chatToolEstimates(t, run))
		})
	}
}

// TestGatewayToolLoopOnChatProvider proves that the hosted tools of a Chat provider are
// charged in every turn of a gateway tool loop.
func TestGatewayToolLoopOnChatProvider(t *testing.T) {
	ensureResponseFallbackFixtures(t)
	_, executed := heliumMCPRegisterNamedProbe(t, "docs_lookup", nil)
	require.NoError(t, model.DB.Model(&model.MCPServer{}).Where("name = ?", "gemini4-claude-mcp").
		Update("tool_pricing", model.MCPToolPricingMap{"docs_lookup": {QuotaPerCall: 700}}).Error)
	const used = `,"executed_tools":[{"index":0,"name":"browser.search"},{"index":1,"name":"browser.open"}]`
	first, _ := chatToolAnswer(used+`,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"docs_lookup","arguments":"{}"}}]`, "")
	last, _ := chatToolAnswer(used, "")
	options := chatToolOptions(channeltype.Groq, `,"tools":[{"type":"docs_lookup"},{"type":"browser_search"}]`, false)
	options.Rounds = []string{strings.Replace(first, `"finish_reason":"stop"`, `"finish_reason":"tool_calls"`, 1), last}
	run := runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.EqualValues(t, 2, run.Calls)
	require.EqualValues(t, 1, executed.Load())
	require.Contains(t, sentTools(t, run.Last), `"browser_search"`)
	require.Equal(t, 2*(chatToolTokens+2500+500)+700, run.Charge)
}

// TestHostedToolStateAfterRetry proves that a retry on another channel does not pay for
// the hosted tools of the abandoned attempt.
func TestHostedToolStateAfterRetry(t *testing.T) {
	options := chatToolOptions(channeltype.Groq, "", false)
	options.Response, _ = chatToolAnswer("", "")
	options.Prepare = func(c *gin.Context) {
		// Both channels price the tool, so a turn that is kept would be charged.
		meta := &metalib.Meta{ChannelId: fallbackChannelID + 1, ChannelType: channeltype.Groq, ActualModelName: "openai/gpt-oss-120b"}
		request := &relaymodel.GeneralOpenAIRequest{Model: meta.ActualModelName, Tools: []relaymodel.Tool{{Type: "browser_search"}}}
		require.NoError(t, tooling.ValidateChatBuiltinTools(c, request, meta, nil, &groq.Adaptor{}))
		// One turn of a gateway tool loop was answered before the attempt failed.
		answer := &http.Response{Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"executed_tools":[{"index":0,"name":"browser.search"}]},"finish_reason":"tool_calls"}]}`))}
		tooling.ObserveHostedTools(c, meta, answer)
		_, err := io.Copy(io.Discard, answer.Body)
		require.NoError(t, err)
		tooling.FinishHostedToolRound(c, meta)
		ResetPerAttemptBillingForRetry(c.Request.Context(), c)
	}
	run := runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.Equal(t, chatToolTokens, run.Charge)
}
