package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// chatVendorFields are fields this gateway has no type for: whole ones, and members of
// objects it knows.
const chatVendorFields = `,"plugins":[{"id":"file-parser","pdf":{"engine":"native"}}],"transforms":["middle-out"],"x_vendor":{"a":[1,2.50]},` +
	`"provider":{"only":["first"],"allow_fallbacks":false,"max_price":{"prompt":1}},"reasoning":{"max_tokens":200,"exclude":true},` +
	`"web_search_options":{"enable":true,"search_context_size":"low"}`

// mapChatModel turns the request of chatToolOptions into one for a mapped model.
// Parameters: options is a request for an unmapped model. Returns: the mapped one.
func mapChatModel(options hostedHTTPOptions) hostedHTTPOptions {
	options.Body = strings.Replace(options.Body, fmt.Sprintf("%q", options.Model), `"alias"`, 1)
	options.Unmapped = false
	return options
}

// chatWireFields decodes the body a provider received. Parameters: t fails without a
// request and run is the finished request. Returns: the root fields.
func chatWireFields(t *testing.T, run hostedHTTPRun) map[string]json.RawMessage {
	t.Helper()
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	var root map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(run.Sent), &root), run.Sent)
	return root
}

// TestMappedModelKeepsUnknownFields proves that a Chat provider receives the caller's
// fields that this gateway does not know, whether or not the model is mapped or the
// body is rebuilt for another reason.
func TestMappedModelKeepsUnknownFields(t *testing.T) {
	want := map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal([]byte(`{`+chatVendorFields[1:]+`}`), &want))
	for name, channel := range map[string]int{
		"openrouter": channeltype.OpenRouter, "baidu": channeltype.BaiduV2, "alibaba": channeltype.AliBailian, "doubao": channeltype.Doubao,
		"siliconflow": channeltype.SiliconFlow, "compatible": channeltype.OpenAICompatible, "custom": channeltype.Custom,
	} {
		for reason, extra := range map[string]string{"plain": "", "response_format": `,"response_format":{"type":"json_object"}`, "usage_enforced": ""} {
			for _, stream := range []bool{false, true} {
				for _, mapped := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/stream=%t/mapped=%t", name, reason, stream, mapped), func(t *testing.T) {
						previous := config.EnforceIncludeUsage
						config.EnforceIncludeUsage = reason == "usage_enforced"
						t.Cleanup(func() { config.EnforceIncludeUsage = previous })
						fields := chatVendorFields
						if channel == channeltype.AliBailian || channel == channeltype.SiliconFlow {
							// These have no such field, see TestBailianSearchOptions and TestIgnoredSearchOptionsAreRefused.
							fields = fields[:strings.Index(fields, `,"web_search_options"`)]
						}
						options := chatToolOptions(channel, fields+extra, stream)
						options.Response, options.Events = chatToolAnswer("", "")
						if mapped {
							options = mapChatModel(options)
						}
						root := chatWireFields(t, runHostedHTTP(t, options))
						require.JSONEq(t, `"provider-model"`, string(root["model"]))
						for field, value := range want {
							if !strings.Contains(fields, `"`+field+`"`) {
								continue
							}
							require.JSONEq(t, string(value), string(root[field]), "field %s", field)
						}
						if stream && reason == "usage_enforced" {
							require.JSONEq(t, `{"include_usage":true}`, string(root["stream_options"]))
						}
					})
				}
			}
		}
	}
}

// TestMappedModelKeepsFieldRules proves that the rules which remove or change a field
// still hold for a mapped model whose unknown fields are kept.
func TestMappedModelKeepsFieldRules(t *testing.T) {
	const kept = `,"x_vendor":1`
	send := func(t *testing.T, channel int, fields string, change func(*hostedHTTPOptions)) hostedHTTPRun {
		t.Helper()
		options := mapChatModel(chatToolOptions(channel, fields, false))
		options.Response, _ = chatToolAnswer("", "")
		if change != nil {
			change(&options)
		}
		return runHostedHTTP(t, options)
	}
	for name, tc := range map[string]struct {
		fields string
		absent []string
		equal  map[string]string
	}{
		"nested_extensions":       {fields: kept + `,"extra_body":{"plugins":[{"id":"web"}],"service_tier":"priority","n":9,"top_k":3}`, absent: []string{"extra_body", "plugins", "service_tier", "n"}, equal: map[string]string{"top_k": "3"}},
		"cache_key_of_the_caller": {fields: kept + `,"prompt_cache_key":"tenant"`, absent: []string{"prompt_cache_key"}},
		"claude_controls":         {fields: kept + `,"output_config":{"effort":"low"}`, absent: []string{"output_config"}},
		"cache_lifetime":          {fields: kept + `,"prompt_cache_options":{"ttl":"12h"}`, absent: []string{"prompt_cache_options"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := chatWireFields(t, send(t, channeltype.OpenAICompatible, tc.fields, nil))
			require.JSONEq(t, "1", string(root["x_vendor"]))
			for _, field := range tc.absent {
				require.NotContains(t, root, field)
			}
			for field, value := range tc.equal {
				require.JSONEq(t, value, string(root[field]))
			}
		})
	}
	t.Run("other_spelling_of_a_known_field", func(t *testing.T) {
		run := send(t, channeltype.OpenAICompatible, kept+`,"N":5`, nil)
		require.NotNil(t, run.Err)
		require.Contains(t, run.Err.Message, `"N"`)
		require.Zero(t, run.Calls)
	})
	t.Run("default_output_limit", func(t *testing.T) {
		previous := config.DefaultMaxToken
		config.DefaultMaxToken = 777
		t.Cleanup(func() { config.DefaultMaxToken = previous })
		root := chatWireFields(t, send(t, channeltype.OpenAICompatible, kept, func(options *hostedHTTPOptions) {
			options.Body = strings.Replace(options.Body, `"max_tokens":64,`, "", 1)
		}))
		reference := chatWireFields(t, send(t, channeltype.OpenAICompatible, "", func(options *hostedHTTPOptions) {
			options.Body = strings.Replace(options.Body, `"max_tokens":64,`, "", 1)
		}))
		delete(root, "x_vendor")
		require.Equal(t, reference, root, "nothing but the unknown field differs")
	})
	t.Run("usage_of_a_stream", func(t *testing.T) {
		previous := config.EnforceIncludeUsage
		config.EnforceIncludeUsage = true
		t.Cleanup(func() { config.EnforceIncludeUsage = previous })
		options := mapChatModel(chatToolOptions(channeltype.OpenAICompatible, kept+`,"stream_options":{"include_usage":false,"x_chunk":1}`, true))
		_, options.Events = chatToolAnswer("", "")
		root := chatWireFields(t, runHostedHTTP(t, options))
		require.Contains(t, string(root["stream_options"]), `"include_usage":true`, "the caller cannot switch the receipt off")
		require.JSONEq(t, "1", string(root["x_vendor"]))
	})
	t.Run("system_prompt_of_the_channel", func(t *testing.T) {
		forced := func(options *hostedHTTPOptions) {
			options.Prepare = func(c *gin.Context) { c.Set(ctxkey.SystemPrompt, "Only talk about cats.") }
		}
		root := chatWireFields(t, send(t, channeltype.OpenRouter, kept, forced))
		require.NotContains(t, root, "x_vendor", "a field of unknown meaning could undo the operator's prompt")
		require.Contains(t, string(root["messages"]), "Only talk about cats.")
		run := send(t, channeltype.OpenRouter, kept+`,"preset":"mine"`, forced)
		require.NotNil(t, run.Err, "a preset could replace the operator's prompt")
		require.Contains(t, run.Err.Message, "preset")
		require.Zero(t, run.Calls)
	})
	t.Run("other_models_on_a_provider_that_reports_its_cost", func(t *testing.T) {
		run := send(t, channeltype.OpenRouter, `,"models":["expensive-model"],"route":"fallback"`, func(options *hostedHTTPOptions) {
			options.Response, _ = chatToolAnswer("", `,"cost":0.05`)
		})
		require.JSONEq(t, `["expensive-model"]`, string(chatWireFields(t, run)["models"]))
		require.EqualValues(t, 25_000, run.Charge, "the reported cost of the model that answered")
	})
}

// TestMappedModelFieldsArePriced proves that a field which makes the provider charge
// more is charged, or refused, for a mapped model exactly as for an unmapped one.
func TestMappedModelFieldsArePriced(t *testing.T) {
	operator := &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"web_search": {QuotaPerCall: 700}}}
	for name, tc := range map[string]struct {
		channel       int
		fields, usage string
		tooling       *model.ChannelToolingConfig
		sent          string // field the provider must receive
		charge        int64  // beyond the tokens
	}{
		"openrouter_plugin":           {channel: channeltype.OpenRouter, fields: `,"plugins":[{"id":"web"}]`, sent: "plugins", charge: 10_000},
		"openrouter_plugin_with_cost": {channel: channeltype.OpenRouter, fields: `,"plugins":[{"id":"web"}]`, usage: `,"cost":0.05`, sent: "plugins", charge: 25_000 - chatToolTokens},
		"openrouter_other_plugin":     {channel: channeltype.OpenRouter, fields: `,"plugins":[{"id":"file-parser","pdf":{"engine":"mistral-ocr"}}]`, usage: `,"cost":0.05`, sent: "plugins", charge: 25_000 - chatToolTokens},
		"baidu_search":                {channel: channeltype.BaiduV2, fields: `,"web_search":{"enable":true}`, usage: `,"prompt_tokens_details":{"web_search":2}`, sent: "web_search", charge: 2 * 358},
		"alibaba_search":              {channel: channeltype.AliBailian, fields: `,"enable_search":true`, sent: "enable_search", charge: 215},
		"unknown_plugin":              {channel: channeltype.OpenAICompatible, fields: `,"plugins":[{"id":"web"}]`, tooling: operator, sent: "plugins", charge: 10 * 700},
		"unknown_switch":              {channel: channeltype.OpenAICompatible, fields: `,"enable_search":true`, tooling: operator, sent: "enable_search", charge: 10 * 700},
		"unknown_nested_switch":       {channel: channeltype.OpenAICompatible, fields: `,"extra_body":{"enable_search":true}`, tooling: operator, sent: "enable_search", charge: 10 * 700},
		"unknown_object":              {channel: channeltype.Custom, fields: `,"web_search":{"enable":true}`, tooling: operator, sent: "web_search", charge: 10 * 700},
		"unknown_live_search":         {channel: channeltype.OpenAICompatible, fields: `,"search_parameters":{"mode":"auto"}`, tooling: operator, sent: "search_parameters", charge: 10 * 700},
		"unknown_live_search_off":     {channel: channeltype.OpenAICompatible, fields: `,"search_parameters":{"mode":"off"}`, tooling: operator, sent: "search_parameters"},
		"unknown_switch_off":          {channel: channeltype.OpenAICompatible, fields: `,"enable_search":false,"web_search":{"enable":false},"plugins":[{"id":"file-parser"}]`, tooling: operator, sent: "web_search"},
		"unknown_without_a_price":     {channel: channeltype.OpenAICompatible, fields: `,"plugins":[{"id":"web"}]`, sent: "plugins"},
	} {
		for _, mapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mapped=%t", name, mapped), func(t *testing.T) {
				options := chatToolOptions(tc.channel, tc.fields, false)
				options.Response, _ = chatToolAnswer("", tc.usage)
				options.Tooling = tc.tooling
				if mapped {
					options = mapChatModel(options)
				}
				run := runHostedHTTP(t, options)
				require.Contains(t, chatWireFields(t, run), tc.sent)
				require.Equal(t, chatToolTokens+tc.charge, run.Charge)
			})
		}
	}
	t.Run("disallowed", func(t *testing.T) {
		options := mapChatModel(chatToolOptions(channeltype.OpenAICompatible, `,"plugins":[{"id":"web"}]`, false))
		options.Tooling = &model.ChannelToolingConfig{Whitelist: []string{"code_interpreter"}, Pricing: operator.Pricing}
		run := runHostedHTTP(t, options)
		require.NotNil(t, run.Err)
		require.Contains(t, run.Err.Message, "web plugin")
		require.Zero(t, run.Calls)
		require.Zero(t, run.Charge)
	})
	for _, spelling := range []string{`"service_tier"`, `"Service_Tier"`} {
		for _, mapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("tier/%s/mapped=%t", strings.Trim(spelling, `"`), mapped), func(t *testing.T) {
				options := chatToolOptions(channeltype.Azure, `,"x_vendor":1,`+spelling+`:"priority"`, false)
				options.Response, _ = chatToolAnswer("", "")
				if mapped {
					options = mapChatModel(options)
				}
				run := runHostedHTTP(t, options)
				require.NotNil(t, run.Err, run.Sent)
				require.Contains(t, run.Err.Message, "service_tier")
				require.Zero(t, run.Calls)
				require.Zero(t, run.Charge)
			})
		}
	}
}

// TestGatewayToolLoopSearchOfTheModelName proves that a search which the model name
// turns on is charged in every turn of a gateway tool loop, since each turn sends it.
func TestGatewayToolLoopSearchOfTheModelName(t *testing.T) {
	ensureResponseFallbackFixtures(t)
	heliumMCPRegisterNamedProbe(t, "docs_lookup", nil)
	require.NoError(t, model.DB.Model(&model.MCPServer{}).Where("name = ?", "gemini4-claude-mcp").
		Update("tool_pricing", model.MCPToolPricingMap{"docs_lookup": {QuotaPerCall: 700}}).Error)
	first, _ := chatToolAnswer(`,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"docs_lookup","arguments":"{}"}}]`, "")
	last, _ := chatToolAnswer("", "")
	options := chatToolOptions(channeltype.OpenRouter, `,"tools":[{"type":"docs_lookup"}]`, false)
	options.Body = strings.Replace(options.Body, options.Model, options.Model+":online", 1)
	options.Model += ":online"
	options.Rounds = []string{strings.Replace(first, `"finish_reason":"stop"`, `"finish_reason":"tool_calls"`, 1), last}
	run := runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.EqualValues(t, 2, run.Calls)
	require.Contains(t, run.Last, `"provider-model:online"`)
	require.Equal(t, 2*(chatToolTokens+10_000)+700, run.Charge)
}
