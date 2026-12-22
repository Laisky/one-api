package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// chatToolTokens is the token charge of every answer in these tests: 1,000 input and
// 100 output tokens at one quota each.
const chatToolTokens = int64(1100)

// chatToolAnswer renders a Chat answer. Parameters: message and usage are more fields
// of the message and of the usage object, starting with a comma, or empty. Returns:
// the buffered answer and the events of the same answer as a stream.
func chatToolAnswer(message, usage string) (string, []string) {
	const head = `"id":"chatcmpl_1","created":1,"model":"provider-model"`
	counted := `"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100` + usage + `}`
	buffered := `{` + head + `,"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Done."` + message + `},"finish_reason":"stop"}],` + counted + `}`
	chunk := `{` + head + `,"object":"chat.completion.chunk","choices":[%s]%s}`
	return buffered, []string{
		fmt.Sprintf(chunk, `{"index":0,"delta":{"role":"assistant","content":""`+message+`},"finish_reason":null}`, ""),
		fmt.Sprintf(chunk, `{"index":0,"delta":{"content":"Done."},"finish_reason":null}`, ""),
		fmt.Sprintf(chunk, `{"index":0,"delta":{},"finish_reason":"stop"}`, ""),
		fmt.Sprintf(chunk, "", ","+counted),
		"[DONE]",
	}
}

// runChatTool relays one Chat request with hosted tools to a loopback Chat provider.
// Parameters: t owns the fixtures, channel is the channel type, fields are the caller's
// tool fields starting with a comma, tooling is the operator's tool policy, and message
// and usage extend the answer as for chatToolAnswer. Returns: the outcome.
func runChatTool(t *testing.T, channel int, fields string, tooling *model.ChannelToolingConfig, stream bool, message, usage string) hostedHTTPRun {
	t.Helper()
	options := chatToolOptions(channel, fields, stream)
	options.Tooling = tooling
	options.Response, options.Events = chatToolAnswer(message, usage)
	return runHostedHTTP(t, options)
}

// chatToolOptions describes a Chat request to a Chat provider without its answer.
// Parameters: channel is the channel type, fields are the caller's tool fields starting
// with a comma, and stream asks for a stream. Returns: the options.
func chatToolOptions(channel int, fields string, stream bool) hostedHTTPOptions {
	name := "provider-model"
	if channel == channeltype.Zhipu || channel == channeltype.Zai {
		name = "glm-4.7" // selects the Chat version of the API
	}
	return hostedHTTPOptions{
		Path: "/v1/chat/completions", Channel: channel, Model: name, Unmapped: true, Stream: stream,
		Body:  fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"max_tokens":64,"stream":%t%s}`, name, stream, fields),
		Price: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1},
	}
}

// chatToolEstimates returns the tool charges the consume log labels as upper bounds.
// Parameters: t fails without a log and run is the finished request. Returns: "tool:
// reason" entries.
func chatToolEstimates(t *testing.T, run hostedHTTPRun) []string {
	t.Helper()
	require.NotNil(t, run.Log)
	var estimates []string
	entries, _ := run.Log.Metadata["billing_estimated_tools"].([]any)
	for _, entry := range entries {
		estimates = append(estimates, fmt.Sprint(entry))
	}
	require.Equal(t, len(estimates) > 0, run.Log.Metadata[model.LogMetadataKeyEstimatedCharge] == true, "%v", run.Log.Metadata)
	return estimates
}

// TestChatHostedToolCharges proves that the hosted tools of providers that speak Chat
// Completions cost what the provider's price list says: as often as the answer reports
// a use, and as often as the request allows where the provider reports nothing.
func TestChatHostedToolCharges(t *testing.T) {
	const (
		zhipu = `,"tools":[{"type":"web_search","web_search":{%s}}]`
	)
	for name, tc := range map[string]struct {
		channel        int
		fields         string
		message, usage string
		charge         int64
		// estimate is the label of a charge the answer does not prove.
		estimate string
	}{
		// USD 0.005 per search and 0.001 per opened page.
		"groq_browser": {channel: channeltype.Groq, fields: `,"tools":[{"type":"browser_search"}]`,
			message: `,"executed_tools":[{"index":0,"name":"browser.search","type":"function","arguments":"{}"},{"index":1,"name":"browser.open","type":"function","arguments":"{}"},{"index":2,"name":"browser.search","type":"function","arguments":"{}"}]`,
			charge:  2*2500 + 500},
		"groq_browser_unnamed": {channel: channeltype.Groq, fields: `,"tools":[{"type":"browser_search"}]`,
			message: `,"executed_tools":[{"index":0,"type":"function","arguments":"{}"}]`, charge: 2500, estimate: "browser_search: tool_kind_unknown"},
		"groq_browser_unused": {channel: channeltype.Groq, fields: `,"tools":[{"type":"browser_search"}]`},
		"groq_code_unused":    {channel: channeltype.Groq, fields: `,"tools":[{"type":"code_interpreter"}]`},
		// USD 0.18 per hour: the request took less than one second.
		"groq_code": {channel: channeltype.Groq, fields: `,"tools":[{"type":"code_interpreter"}]`,
			message: `,"executed_tools":[{"index":0,"name":"python","type":"function","arguments":"{}","code_results":[{"text":"4"}]}]`, charge: 25, estimate: "code_interpreter_second: tool_run_time_not_reported"},
		// CNY 0.03 and 0.05 per search, and USD 0.01.
		"zhipu_pro":        {channel: channeltype.Zhipu, fields: fmt.Sprintf(zhipu, `"enable":true,"search_engine":"search_pro"`), charge: 10 * 2143, estimate: "search_pro: tool_uses_not_reported"},
		"zhipu_any_engine": {channel: channeltype.Zhipu, fields: fmt.Sprintf(zhipu, `"enable":true`), charge: 10 * 3572, estimate: "search_pro_sogou: tool_uses_not_reported"},
		"zhipu_forced":     {channel: channeltype.Zhipu, fields: fmt.Sprintf(zhipu, `"search_query":"news","search_engine":"search_std"`), charge: 10 * 715, estimate: "search_std: tool_uses_not_reported"},
		"zhipu_off":        {channel: channeltype.Zhipu, fields: fmt.Sprintf(zhipu, `"enable":false`)},
		"zhipu_default":    {channel: channeltype.Zhipu, fields: fmt.Sprintf(zhipu, `"search_engine":"search_pro"`)},
		"zai":              {channel: channeltype.Zai, fields: fmt.Sprintf(zhipu, `"enable":true,"search_engine":"search-prime"`), charge: 10 * 5000, estimate: "web_search: tool_uses_not_reported"},
		// CNY 0.02 per search.
		"doubao":        {channel: channeltype.Doubao, fields: `,"web_search_options":{}`, usage: `,"tool_usage":{"web_search":3}`, charge: 3 * 1429},
		"doubao_unused": {channel: channeltype.Doubao, fields: `,"web_search_options":{}`},
		// CNY 0.005 per search.
		"baidu":        {channel: channeltype.BaiduV2, fields: `,"web_search":{"enable":true}`, usage: `,"prompt_tokens_details":{"web_search":2}`, charge: 2 * 358},
		"baidu_option": {channel: channeltype.BaiduV2, fields: `,"web_search_options":{}`, usage: `,"prompt_tokens_details":{"web_search":1}`, charge: 358},
		// CNY 0.003 and 0.004 per search.
		"alibaba":             {channel: channeltype.AliBailian, fields: `,"enable_search":true,"include_tool_usage":true`, usage: `,"x_tools":{"search":{"count":1}}`, charge: 215},
		"alibaba_agent":       {channel: channeltype.AliBailian, fields: `,"enable_search":true,"search_options":{"search_strategy":"agent"},"include_tool_usage":true`, usage: `,"x_tools":{"search":{"count":4}}`, charge: 4 * 286},
		"alibaba_zero":        {channel: channeltype.AliBailian, fields: `,"enable_search":true,"include_tool_usage":true`, usage: `,"x_tools":{"search":{"count":0}}`},
		"alibaba_uncounted":   {channel: channeltype.AliBailian, fields: `,"enable_search":true`, charge: 215, estimate: "web_search_turbo: tool_uses_not_reported"},
		"alibaba_agent_blind": {channel: channeltype.AliBailian, fields: `,"enable_search":true,"search_options":{"search_strategy":"agent_max"}`, charge: 10 * 286, estimate: "web_search_agent: tool_uses_not_reported"},
		"alibaba_off":         {channel: channeltype.AliBailian, fields: `,"enable_search":false`},
		// CNY 0.03 per search.
		"moonshot": {channel: channeltype.Moonshot, fields: `,"tools":[{"type":"builtin_function","function":{"name":"$web_search"}}]`,
			message: `,"tool_calls":[{"index":0,"id":"call_1","type":"builtin_function","function":{"name":"$web_search","arguments":"{}"}}]`, charge: 2143},
		"moonshot_unused": {channel: channeltype.Moonshot, fields: `,"tools":[{"type":"builtin_function","function":{"name":"$web_search"}}]`},
		// No fee since 2026-11-18.
		"deepseek_free": {channel: channeltype.DeepSeek, fields: `,"tools":[{"type":"deepseek_read_url"}]`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				run := runChatTool(t, tc.channel, tc.fields, nil, stream, tc.message, tc.usage)
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.EqualValues(t, 1, run.Calls)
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
