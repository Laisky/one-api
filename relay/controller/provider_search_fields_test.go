package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestBailianSearchOptions proves that web_search_options turns on Alibaba Model Studio's
// own search, which has another name there, and costs what that search costs: CNY 3 per
// thousand for the default strategy and CNY 4 for max.
func TestBailianSearchOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		fields string
		charge int64
	}{
		"options":          {`,"web_search_options":{"search_context_size":"low"}`, 215},
		"options_strategy": {`,"web_search_options":{},"search_options":{"search_strategy":"max"}`, 286},
		"options_and_own":  {`,"web_search_options":{},"enable_search":true`, 215},
		"none":             {`,"web_search_options":null`, 0},
	} {
		for _, stream := range []bool{false, true} {
			for _, mapped := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/mapped=%t", name, stream, mapped), func(t *testing.T) {
					options := chatToolOptions(channeltype.AliBailian, tc.fields, stream)
					options.Response, options.Events = chatToolAnswer("", "")
					if mapped {
						options = mapChatModel(options)
					}
					run := runHostedHTTP(t, options)
					root := chatWireFields(t, run)
					if tc.charge > 0 {
						require.NotContains(t, root, "web_search_options")
						require.JSONEq(t, "true", string(root["enable_search"]))
					} else {
						require.NotContains(t, root, "enable_search")
					}
					require.Equal(t, chatToolTokens+tc.charge, run.Charge)
				})
			}
		}
	}
}

// TestSparkSearchIsOffUnlessRequested proves that iFlytek, whose models search on their
// own at an unpublished price, is told not to, in every caller format, and that a search
// which the caller asks for needs a price and is charged.
func TestSparkSearchIsOffUnlessRequested(t *testing.T) {
	spark := func(name, path, fields string) hostedHTTPOptions {
		options := servedOptions(servedRoute{path: path, wire: "chat", channel: channeltype.XunfeiV2}, name, name, fields, false, false)
		options.Price = &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1}
		return options
	}
	const off = `{"type":"web_search","web_search":{"enable":false}}`
	for name, searches := range map[string]bool{"generalv3": true, "generalv3.5": true, "4.0Ultra": true, "max-32k": true, "pro-128k": true, "lite": false, "spark-x": false} {
		for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
			t.Run(name+path, func(t *testing.T) {
				run := runHostedHTTP(t, spark(name, path, ""))
				root := chatWireFields(t, run)
				if searches {
					require.JSONEq(t, `[`+off+`]`, string(root["tools"]))
				} else {
					require.NotContains(t, root, "tools")
				}
				require.EqualValues(t, 1100, run.Charge)
			})
		}
	}
	const function = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}`
	operator := &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"web_search": {QuotaPerCall: 700}}}
	for name, tc := range map[string]struct {
		fields string
		// enabled is the search setting the provider must receive.
		enabled bool
	}{
		"functions":    {`,"tools":[` + function + `]`, false},
		"switched_off": {`,"tools":[` + function + `,` + off + `]`, false},
		"tool":         {`,"tools":[{"type":"web_search","web_search":{"enable":true}}]`, true},
		"options":      {`,"web_search_options":{}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			options := spark("4.0Ultra", "/v1/chat/completions", tc.fields)
			run := runHostedHTTP(t, options)
			if tc.enabled {
				require.NotNil(t, run.Err, "the search has no published price")
				require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
				require.Contains(t, run.Err.Message, "web_search")
				require.Zero(t, run.Calls)
				options.Tooling = operator
				run = runHostedHTTP(t, options)
			}
			root := chatWireFields(t, run)
			require.NotContains(t, root, "web_search_options")
			var tools []struct {
				Type      string `json:"type"`
				WebSearch *struct {
					Enable bool `json:"enable"`
				} `json:"web_search"`
			}
			require.NoError(t, json.Unmarshal(root["tools"], &tools))
			settings := 0
			for _, tool := range tools {
				if tool.Type == "web_search" {
					settings++
					require.NotNil(t, tool.WebSearch)
					require.Equal(t, tc.enabled, tool.WebSearch.Enable)
				}
			}
			require.Equal(t, 1, settings, run.Sent)
			require.Equal(t, strings.Contains(tc.fields, "lookup"), strings.Contains(run.Sent, "lookup"))
			want := int64(1100)
			if tc.enabled {
				want += 10 * 700 // iFlytek does not report how often it searched
			}
			require.Equal(t, want, run.Charge)
		})
	}
}

// TestIgnoredSearchOptionsAreRefused proves that web_search_options is refused by name
// where the provider ignores it, instead of being answered without a search.
func TestIgnoredSearchOptionsAreRefused(t *testing.T) {
	for name, channel := range map[string]int{"siliconflow": channeltype.SiliconFlow, "stepfun": channeltype.StepFun} {
		for _, mapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mapped=%t", name, mapped), func(t *testing.T) {
				options := chatToolOptions(channel, `,"web_search_options":{}`, false)
				options.Response, _ = chatToolAnswer("", "")
				if mapped {
					options = mapChatModel(options)
				}
				run := runHostedHTTP(t, options)
				require.NotNil(t, run.Err)
				require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
				require.Contains(t, run.Err.Message, "web_search_options")
				require.Zero(t, run.Calls)
				require.Zero(t, run.Charge)
			})
		}
	}
}
