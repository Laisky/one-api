package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestNativeChatRefusesSearchItCannotRun proves that a channel whose own API has no
// field for the search a Chat caller asks for says so, instead of answering without the
// search, and that the provider is not called.
func TestNativeChatRefusesSearchItCannotRun(t *testing.T) {
	operator := &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"web_search": {QuotaPerCall: 700}}}
	for name, tc := range map[string]struct {
		channel int
		model   string
		names   string // what the refusal says, web_search_options or web_search if empty
	}{
		"tencent":     {channel: channeltype.Tencent},
		"baidu":       {channel: channeltype.Baidu},
		"zhipu_v3":    {channel: channeltype.Zhipu, model: "chatglm_turbo", names: "web_search"},
		"cohere":      {channel: channeltype.Cohere},
		"coze":        {channel: channeltype.Coze},
		"cloudflare":  {channel: channeltype.Cloudflare},
		"ollama":      {channel: channeltype.Ollama},
		"replicate":   {channel: channeltype.Replicate},
		"palm":        {channel: channeltype.PaLM},
		"xunfei":      {channel: channeltype.Xunfei},
		"aiproxy_lib": {channel: channeltype.AIProxyLibrary},
		"gemini":      {channel: channeltype.Gemini},
		"bedrock":     {channel: channeltype.AwsClaude, model: "llama3-3-70b-128k", names: "web_search|'tools'"},
	} {
		for request, asked := range map[string][2]string{
			"options": {`,"web_search_options":{"search_context_size":"low"}`, "web_search_options"},
			"tool":    {`,"tools":[{"type":"web_search"}]`, "web_search"},
		} {
			for _, priced := range []bool{false, true} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/priced=%t/stream=%t", name, request, priced, stream), func(t *testing.T) {
						if name == "cloudflare" && priced {
							t.Skip("its Chat API has the field, so the operator's price admits it")
						}
						options := chatToolOptions(tc.channel, asked[0], stream)
						if tc.model != "" {
							options.Model = tc.model
						}
						if priced {
							options.Tooling = operator
						}
						if tc.channel == channeltype.Tencent {
							options.Prepare = func(c *gin.Context) { c.Request.Header.Set("Authorization", "Bearer 1|id|key") }
						}
						options = mapChatModel(options)
						run := runHostedHTTP(t, options)
						require.NotNil(t, run.Err, run.Sent)
						require.Equal(t, http.StatusBadRequest, run.Err.StatusCode, run.Err.Message)
						names := tc.names
						if names == "" {
							names = asked[1]
						}
						require.Regexp(t, names, run.Err.Message)
						require.Zero(t, run.Calls)
						require.Zero(t, run.Charge)
					})
				}
			}
		}
	}
}

// TestAlibabaNativeSearch proves that each way to ask for a search reaches Alibaba's
// native API as its own switch and costs what its price list says.
func TestAlibabaNativeSearch(t *testing.T) {
	for name, tc := range map[string]struct {
		model, fields, usage string
		search               bool
		options              string
		charge               int64
		estimate             string
	}{
		"nothing":            {},
		"off":                {fields: `,"enable_search":false`},
		"model_suffix":       {model: "provider-model-internet", search: true, usage: `,"plugins":{"search":{"count":1}}`, charge: 215},
		"chat_options":       {fields: `,"web_search_options":{}`, search: true, usage: `,"plugins":{"search":{"count":1}}`, charge: 215},
		"own_switch":         {fields: `,"enable_search":true`, search: true, usage: `,"plugins":{"search":{"count":1}}`, charge: 215},
		"own_switch_blind":   {fields: `,"enable_search":true`, search: true, charge: 215, estimate: "web_search_turbo: tool_uses_not_reported"},
		"nested_switch":      {fields: `,"extra_body":{"enable_search":true}`, search: true, usage: `,"plugins":{"search":{"count":1}}`, charge: 215},
		"no_search_happened": {fields: `,"enable_search":true`, search: true, usage: `,"plugins":{"search":{"count":0}}`},
		"strategy": {fields: `,"enable_search":true,"search_options":{"search_strategy":"agent","forced_search":true}`, search: true,
			options: `{"search_strategy":"agent","forced_search":true}`, usage: `,"plugins":{"search":{"count":4}}`, charge: 4 * 286},
		"strategy_blind": {fields: `,"enable_search":true,"search_options":{"search_strategy":"agent"}`, search: true,
			options: `{"search_strategy":"agent"}`, charge: 10 * 286, estimate: "web_search_agent: tool_uses_not_reported"},
		"options_without_switch": {fields: `,"search_options":{"search_strategy":"agent"}`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				options := chatToolOptions(channeltype.Ali, tc.fields, stream)
				if tc.model != "" {
					options.Model = tc.model
				}
				options = mapChatModel(options)
				answer := func(finish string) string {
					return `{"request_id":"r1","output":{"choices":[{"finish_reason":` + finish + `,"message":{"role":"assistant","content":"hello"}}]},"usage":{"input_tokens":1000,"output_tokens":100` + tc.usage + `}}`
				}
				options.Response, options.Events = answer(`"stop"`), []string{answer(`"null"`), answer(`"stop"`)}
				run := runHostedHTTP(t, options)
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				var wire struct {
					Model      string `json:"model"`
					Parameters struct {
						EnableSearch  bool            `json:"enable_search"`
						SearchOptions json.RawMessage `json:"search_options"`
					} `json:"parameters"`
				}
				require.NoError(t, json.Unmarshal([]byte(run.Sent), &wire), run.Sent)
				require.Equal(t, "provider-model", wire.Model)
				require.Equal(t, tc.search, wire.Parameters.EnableSearch, run.Sent)
				if tc.options == "" {
					require.Empty(t, wire.Parameters.SearchOptions, run.Sent)
				} else {
					require.JSONEq(t, tc.options, string(wire.Parameters.SearchOptions))
				}
				require.Equal(t, chatToolTokens+tc.charge, run.Charge)
				var estimates []string
				if tc.estimate != "" {
					estimates = []string{tc.estimate}
				}
				require.Equal(t, estimates, chatToolEstimates(t, run))
			})
		}
	}
}

// TestSearchOptionsCostWhatIsReported proves that web_search_options on a provider that
// does not document the field cost exactly the searches its answer counts.
func TestSearchOptionsCostWhatIsReported(t *testing.T) {
	for name, tc := range map[string]struct {
		usage  string
		charge int64
	}{
		"nothing_reported": {},
		"two_searches":     {usage: `,"server_side_tool_usage_details":{"web_search_calls":2}`, charge: 2 * 15000},
	} {
		t.Run(name, func(t *testing.T) {
			options := mapChatModel(chatToolOptions(channeltype.Mistral, `,"web_search_options":{}`, false))
			options.Response, _ = chatToolAnswer("", tc.usage)
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.Equal(t, chatToolTokens+tc.charge, run.Charge)
			require.Empty(t, chatToolEstimates(t, run))
		})
	}
}
