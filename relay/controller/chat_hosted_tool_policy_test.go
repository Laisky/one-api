package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// chatToolPrices is a channel tool policy that only sets prices in quota.
func chatToolPrices(prices map[string]int64) *model.ChannelToolingConfig {
	config := &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{}}
	for name, price := range prices {
		config.Pricing[name] = model.ToolPricingLocal{QuotaPerCall: price}
	}
	return config
}

// TestChatHostedToolWithoutPrice proves that a hosted tool whose price a known
// provider does not publish is refused by name before anything is sent, and that the
// operator's price admits it.
func TestChatHostedToolWithoutPrice(t *testing.T) {
	for name, tc := range map[string]struct {
		channel      int
		fields, tool string
		price        string
	}{
		"mistral_library":  {channel: channeltype.Mistral, fields: `,"tools":[{"type":"document_library","library_ids":["lib_1"]}]`, tool: "document_library", price: "document_library"},
		"mistral_search":   {channel: channeltype.Mistral, fields: `,"tools":[{"type":"web_search"}]`, tool: "web_search", price: "web_search"},
		"groq_unknown":     {channel: channeltype.Groq, fields: `,"tools":[{"type":"browser_automation"}]`, tool: "browser_automation", price: "browser_automation"},
		"functions_only":   {channel: channeltype.SiliconFlow, fields: `,"tools":[{"type":"web_search"}]`, tool: "web_search", price: "web_search"},
		"zhipu_retrieval":  {channel: channeltype.Zhipu, fields: `,"tools":[{"type":"retrieval","retrieval":{"knowledge_id":"kb_1"}}]`, tool: "retrieval", price: "retrieval"},
		"beside_function":  {channel: channeltype.Moonshot, fields: `,"tools":[{"type":"function","function":{"name":"lookup"}},{"type":"builtin_function","function":{"name":"$other"}}]`, tool: "builtin_function", price: "$other"},
		"alibaba_declared": {channel: channeltype.AliBailian, fields: `,"tools":[{"type":"web_search"}]`, tool: "web_search", price: "web_search"},
	} {
		t.Run(name, func(t *testing.T) {
			run := runChatTool(t, tc.channel, tc.fields, nil, false, "", "")
			require.NotNil(t, run.Err)
			require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
			require.Contains(t, run.Err.Message, tc.tool)
			require.Zero(t, run.Calls)
			require.Zero(t, run.Charge)

			// The provider documents no counter, so an unreported use is charged.
			run = runChatTool(t, tc.channel, tc.fields, chatToolPrices(map[string]int64{tc.price: 300}), false, "", "")
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.EqualValues(t, 1, run.Calls)
			if tc.channel == channeltype.Mistral || tc.channel == channeltype.Zhipu || tc.channel == channeltype.SiliconFlow {
				require.Equal(t, chatToolTokens+10*300, run.Charge)
				require.Equal(t, []string{tc.price + ": tool_uses_not_reported"}, chatToolEstimates(t, run))
			} else {
				require.Equal(t, chatToolTokens, run.Charge, "the answer reports no use")
			}
		})
	}
}

// TestChatHostedToolOperatorPolicy proves that the channel's tooling replaces the
// provider's prices and that its whitelist decides which tools may run.
func TestChatHostedToolOperatorPolicy(t *testing.T) {
	const (
		browser = `,"tools":[{"type":"browser_search"}]`
		used    = `,"executed_tools":[{"index":0,"name":"browser.search"},{"index":1,"name":"browser.open"},{"index":2,"name":"python","code_results":[]}]`
	)
	run := runChatTool(t, channeltype.Groq, `,"tools":[{"type":"browser_search"},{"type":"code_interpreter"}]`,
		chatToolPrices(map[string]int64{"browser_search": 700, "code_interpreter": 90}), false, used, "")
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.Equal(t, chatToolTokens+2*700+90, run.Charge)
	require.Empty(t, chatToolEstimates(t, run))

	run = runChatTool(t, channeltype.Groq, browser, &model.ChannelToolingConfig{Whitelist: []string{"code_interpreter"}}, false, used, "")
	require.NotNil(t, run.Err)
	require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
	require.Contains(t, run.Err.Message, "browser_search is not allowed")
	require.Zero(t, run.Calls)
	require.Zero(t, run.Charge)

	run = runChatTool(t, channeltype.Groq, browser, &model.ChannelToolingConfig{Whitelist: []string{"browser_search"}}, false, "", "")
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.Equal(t, chatToolTokens, run.Charge)
}

// TestChatHostedToolUnknownProvider proves that a channel whose provider is unknown
// forwards hosted tools unchanged and free, with one warning for the request, and that
// an operator's price is charged.
func TestChatHostedToolUnknownProvider(t *testing.T) {
	const tools = `[{"type":"browser_search"},{"type":"vendor_tool","vendor_setting":{"depth":2}}]`
	for _, channel := range []int{channeltype.OpenAICompatible, channeltype.Custom} {
		core, logs := observer.New(zapcore.WarnLevel)
		lg, err := glog.NewConsoleWithName("chat-hosted-tools", glog.LevelDebug, zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
		require.NoError(t, err)
		options := chatToolOptions(channel, `,"tools":`+tools, false)
		options.Response, _ = chatToolAnswer("", "")
		options.Prepare = func(c *gin.Context) { gmw.SetLogger(c, lg) }
		run := runHostedHTTP(t, options)
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		require.Equal(t, chatToolTokens, run.Charge)
		var sent struct {
			Tools json.RawMessage `json:"tools"`
		}
		require.NoError(t, json.Unmarshal([]byte(run.Sent), &sent))
		require.JSONEq(t, tools, string(sent.Tools))
		warnings := logs.FilterMessageSnippet("without a known price").All()
		require.Len(t, warnings, 1)
		require.Equal(t, []any{"browser_search", "vendor_tool"}, warnings[0].ContextMap()["tools"])

		run = runChatTool(t, channel, `,"tools":`+tools, chatToolPrices(map[string]int64{"vendor_tool": 40}), false, "", "")
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		require.Equal(t, chatToolTokens+10*40, run.Charge)
		require.Equal(t, []string{"vendor_tool: tool_uses_not_reported"}, chatToolEstimates(t, run))

		run = runChatTool(t, channel, `,"tools":`+tools, chatToolPrices(map[string]int64{"vendor_tool": 40}), false, "", `,"tool_usage":{"vendor_tool":2}`)
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		require.Equal(t, chatToolTokens+2*40, run.Charge)
		require.Empty(t, chatToolEstimates(t, run))
	}
}

// TestChatSearchOptionsStayAccepted proves that web_search_options, which many clients
// send to every provider, is still forwarded where the provider reports its searches or
// is not known, and that the gateway adds no search tool of its own to it. Providers
// that ignore the field or name it differently are covered by
// TestIgnoredSearchOptionsAreRefused and TestBailianSearchOptions.
func TestChatSearchOptionsStayAccepted(t *testing.T) {
	for _, channel := range []int{channeltype.OpenAICompatible, channeltype.Doubao, channeltype.OpenRouter} {
		for _, unmapped := range []bool{true, false} {
			options := chatToolOptions(channel, `,"web_search_options":{}`, false)
			options.Response, _ = chatToolAnswer("", `,"cost":0.0001`)
			if options.Unmapped = unmapped; !unmapped {
				options.Body = strings.Replace(options.Body, `"model":"`+options.Model+`"`, `"model":"alias"`, 1)
			}
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.Equal(t, chatToolTokens, run.Charge)
			require.Contains(t, run.Sent, `"web_search_options"`)
			require.Empty(t, sentTools(t, run.Sent))
		}
	}
}

// TestMoonshotSearchIsRefused proves that a request for Moonshot's $web_search, which its
// Chat API ended, is answered with a clear refusal before anything is sent, and that an
// operator who prices the tool still decides.
func TestMoonshotSearchIsRefused(t *testing.T) {
	const (
		fields = `,"tools":[{"type":"builtin_function","function":{"name":"$web_search"}}]`
		call   = `,"tool_calls":[{"index":0,"id":"call_1","type":"builtin_function","function":{"name":"$web_search","arguments":"{}"}}]`
	)
	for _, stream := range []bool{false, true} {
		run := runChatTool(t, channeltype.Moonshot, fields, nil, stream, "", "")
		require.NotNil(t, run.Err)
		require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
		require.Contains(t, run.Err.Message, "Moonshot ended $web_search on Chat Completions")
		require.Zero(t, run.Calls)
		require.Zero(t, run.Charge)

		priced := chatToolPrices(map[string]int64{"$web_search": 700})
		run = runChatTool(t, channeltype.Moonshot, fields, priced, stream, call, "")
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		require.Equal(t, chatToolTokens+700, run.Charge)
		require.Empty(t, chatToolEstimates(t, run))

		spaced := strings.ReplaceAll(fields, "$web_search", " $web_search ")
		run = runChatTool(t, channeltype.Moonshot, spaced, priced, stream, call, "")
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		require.Equal(t, chatToolTokens+700, run.Charge, "spaces around the name change no price")
	}
	provider := ResolveChannelPricingAdaptor(channeltype.Moonshot)
	for name, listed := range provider.GetDefaultModelPricing() {
		require.NotContains(t, listed.SupportedFeatures, "web_search", name)
	}
}

// TestChatHostedToolBrokenAnswer proves that an answer that breaks off before it could
// report the uses costs the most uses its request can have caused.
func TestChatHostedToolBrokenAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		channel        int
		fields         string
		charge         int64
		message, label string
	}{
		"browser": {channel: channeltype.Groq, fields: `,"tools":[{"type":"browser_search"}]`, charge: 10 * 2500, label: "browser_search: tool_uses_not_reported"},
		"listed":  {channel: channeltype.Groq, fields: `,"tools":[{"type":"browser_search"}]`, charge: 10 * 2500, label: "browser_search: tool_uses_not_reported", message: `,"executed_tools":[{"index":0,"name":"browser.search"}]`},
		"code":    {channel: channeltype.Groq, fields: `,"tools":[{"type":"code_interpreter"}]`, charge: 10 * 25, label: "code_interpreter_second: tool_uses_not_reported"},
		"doubao":  {channel: channeltype.Doubao, fields: `,"web_search_options":{}`, charge: 10 * 1429, label: "web_search: tool_uses_not_reported"},
	} {
		t.Run(name, func(t *testing.T) {
			relay := func(fields string) hostedHTTPRun {
				options := chatToolOptions(tc.channel, fields, true)
				_, events := chatToolAnswer(tc.message, "")
				options.Events = events[:2]
				return runHostedHTTP(t, options)
			}
			plain, run := relay(""), relay(tc.fields)
			require.EqualValues(t, 1, run.Calls)
			more := run.Charge - plain.Charge
			require.GreaterOrEqual(t, more, tc.charge)
			require.Less(t, more, tc.charge+30, "the definition itself costs a few prompt tokens")
			require.Equal(t, []string{tc.label}, chatToolEstimates(t, run))
		})
	}
}

// TestChatHostedToolReservation proves that ten uses of a tool are reserved before the
// request is sent, so that no caller can overdraw with it.
func TestChatHostedToolReservation(t *testing.T) {
	options := chatToolOptions(channeltype.Zhipu, `,"tools":[{"type":"web_search","web_search":{"enable":true,"search_engine":"search_pro"}}]`, false)
	options.Response, _ = chatToolAnswer("", "")
	options.Balance = 10 * 2143
	run := runHostedHTTP(t, options)
	require.NotNil(t, run.Err)
	require.Equal(t, http.StatusForbidden, run.Err.StatusCode)
	require.Zero(t, run.Calls)
	require.Zero(t, run.Charge)

	options.Balance = 10*2143 + 5000
	run = runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.Equal(t, chatToolTokens+10*2143, run.Charge)
}

// TestOpenRouterHostedTools proves that OpenRouter's reported cost, which includes its
// server tools, settles the request, and that the tools are charged by count or by the
// request's limit when no cost arrives.
func TestOpenRouterHostedTools(t *testing.T) {
	const search = `,"tools":[{"type":"openrouter:web_search"%s}]%s`
	for name, tc := range map[string]struct {
		model, fields, usage string
		charge               int64
		estimate             string
	}{
		"cost":        {fields: fmt.Sprintf(search, "", ""), usage: `,"cost":0.05,"server_tool_use_details":{"web_search_requests":2}`, charge: 25_000},
		"small_cost":  {fields: fmt.Sprintf(search, "", ""), usage: `,"cost":0.0001`, charge: chatToolTokens},
		"count":       {fields: fmt.Sprintf(search, "", ""), usage: `,"server_tool_use_details":{"web_search_requests":2}`, charge: chatToolTokens + 2*7500},
		"neither":     {fields: fmt.Sprintf(search, "", ""), charge: chatToolTokens + 30*7500, estimate: "openrouter:web_search"},
		"max_uses":    {fields: fmt.Sprintf(search, `,"parameters":{"max_uses":3}`, ""), charge: chatToolTokens + 3*7500, estimate: "openrouter:web_search"},
		"total_limit": {fields: fmt.Sprintf(search, "", `,"max_tool_calls":4`), charge: chatToolTokens + 4*7500, estimate: "openrouter:web_search"},
		"many_results": {fields: fmt.Sprintf(search, `,"parameters":{"max_uses":1,"engine":"firecrawl"}`, ""),
			charge: chatToolTokens + 158_750, estimate: "openrouter:web_search_max"},
		"other_tool": {fields: `,"tools":[{"type":"openrouter:web_fetch","parameters":{"max_uses":2}}]`, charge: chatToolTokens + 2*7500, estimate: "openrouter:web_search"},
		"plugin":     {fields: `,"plugins":[{"id":"web"}]`, charge: chatToolTokens + 10_000, estimate: "web_plugin_exa"},
		"suffix":     {model: "provider-model:online", charge: chatToolTokens + 10_000, estimate: "web_plugin_exa"},
		"options":    {fields: `,"web_search_options":{"search_context_size":"low"}`, charge: chatToolTokens + 25_000, estimate: "openai_native_search_high"},
		"no_plugin":  {fields: `,"plugins":[{"id":"file-parser"}]`, charge: chatToolTokens},
	} {
		t.Run(name, func(t *testing.T) {
			options := chatToolOptions(channeltype.OpenRouter, tc.fields, false)
			if tc.model != "" {
				options.Model = tc.model
			}
			options.Response, _ = chatToolAnswer("", tc.usage)
			options.Balance = 2_000_000
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.Equal(t, tc.charge, run.Charge)
			var estimates []string
			if tc.estimate != "" {
				estimates = []string{tc.estimate + ": tool_uses_not_reported"}
			}
			require.Equal(t, estimates, chatToolEstimates(t, run))
		})
	}
}
