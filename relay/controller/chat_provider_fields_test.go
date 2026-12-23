package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/deepseek"
	"github.com/Laisky/one-api/relay/adaptor/groq"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// Members that providers add to an answer, as they were received from them.
const (
	groqExecutedTools       = `[{"index":0,"type":"browser_search","arguments":"{\"query\":\"q\"}","output":"found","search_results":{"results":[{"title":"T","url":"https://example.com","content":"C","score":0.5}]}}]`
	openRouterReasoning     = `[{"type":"reasoning.encrypted","data":"opaque","id":"rs_1","format":"google-gemini-v1","index":0}]`
	openRouterCitedContent  = `[{"type":"url_citation","url_citation":{"end_index":0,"start_index":0,"title":"T","url":"https://example.com","content":"excerpt"}}]`
	zhipuSearchResults      = `[{"title":"T","link":"https://example.com","content":"C","media":"M","refer":"ref_1","publish_date":"2026-01-01"}]`
	providerFieldsRootPlace = `"object":"chat.completion`
)

// TestChatKeepsProviderAnswerFields proves a Chat client receives the documented members
// with which a provider explains its answer, buffered and streamed, and that a member of
// another kind neither breaks a paid answer nor is passed on when the answer is rebuilt.
func TestChatKeepsProviderAnswerFields(t *testing.T) {
	longPage := strings.Repeat("page ", commonsse.DefaultLineBufferSize/4) // a line that is decoded as a stream
	for name, tc := range map[string]struct {
		channel             int
		message, root, want string
		absent              string
	}{
		"groq_executed_tools":           {channel: channeltype.Groq, message: `,"executed_tools":` + groqExecutedTools, want: `"executed_tools":` + groqExecutedTools},
		"openrouter_reasoning_details":  {channel: channeltype.OpenRouter, message: `,"reasoning_details":` + openRouterReasoning, want: `"reasoning_details":` + openRouterReasoning},
		"openrouter_annotation_content": {channel: channeltype.OpenRouter, message: `,"annotations":` + openRouterCitedContent, want: `"content":"excerpt"`},
		"zhipu_web_search":              {channel: channeltype.Zhipu, root: `"web_search":` + zhipuSearchResults + `,`, want: `"web_search":` + zhipuSearchResults},
		"zhipu_long_web_search":         {channel: channeltype.Zhipu, root: `"web_search":[{"content":"` + longPage + `"}],`, want: longPage},
		"no_list":                       {channel: channeltype.Groq, message: `,"executed_tools":{"note":"odd"},"reasoning_details":"odd"`, want: `"Done."`, absent: "odd"},
		"no_member":                     {channel: channeltype.Zhipu, want: `"Done."`, absent: "web_search"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				options := chatToolOptions(tc.channel, "", stream)
				options.Response, options.Events = chatToolAnswer(tc.message, "")
				options.Response = strings.Replace(options.Response, providerFieldsRootPlace, tc.root+providerFieldsRootPlace, 1)
				options.Events[0] = strings.Replace(options.Events[0], providerFieldsRootPlace, tc.root+providerFieldsRootPlace, 1)
				run := runHostedHTTP(t, options)
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.Contains(t, run.Reply, tc.want)
				require.Contains(t, run.Reply, "Done.")
				if tc.absent != "" {
					require.NotContains(t, run.Reply, tc.absent)
				}
				require.Equal(t, chatToolTokens, run.Charge)
			})
		}
	}
}

// TestProviderAnswerFieldsAreNotReplayed proves the members of a provider's answer that a
// client sends back with the history reach no provider, which would refuse them, except
// the reasoning details that OpenRouter asks its clients to return.
func TestProviderAnswerFieldsAreNotReplayed(t *testing.T) {
	body := `{"model":"chat-model","max_tokens":16,"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":"ok","executed_tools":` + groqExecutedTools + `,"reasoning_details":` + openRouterReasoning + `},
		{"role":"user","content":"more"}],"response_format":{"type":"text"}}`
	for name, tc := range map[string]struct {
		meta     metalib.Meta
		provider adaptor.Adaptor
		details  bool
	}{
		"openrouter": {metalib.Meta{APIType: apitype.OpenAI, ChannelType: channeltype.OpenRouter}, &openai.Adaptor{ChannelType: channeltype.OpenRouter}, true},
		"compatible": {metalib.Meta{APIType: apitype.OpenAI, ChannelType: channeltype.OpenAICompatible, BaseURL: "https://llm.example.com"}, &openai.Adaptor{ChannelType: channeltype.OpenAICompatible}, false},
		"groq":       {metalib.Meta{APIType: apitype.Groq, ChannelType: channeltype.Groq}, &groq.Adaptor{}, false},
		"deepseek":   {metalib.Meta{APIType: apitype.DeepSeek, ChannelType: channeltype.DeepSeek}, &deepseek.Adaptor{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			tc.meta.Mode, tc.meta.OriginModelName, tc.meta.ActualModelName = relaymode.ChatCompletions, "chat-model", "chat-model"
			var sent struct {
				Messages []map[string]json.RawMessage `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(outboundChatBody(t, body, &tc.meta, tc.provider), &sent))
			require.Len(t, sent.Messages, 3)
			require.JSONEq(t, `"ok"`, string(sent.Messages[1]["content"]))
			require.NotContains(t, sent.Messages[1], "executed_tools")
			if !tc.details {
				require.NotContains(t, sent.Messages[1], "reasoning_details")
				return
			}
			require.JSONEq(t, openRouterReasoning, string(sent.Messages[1]["reasoning_details"]))
		})
	}
}

// TestGatewayToolLoopReturnsReasoningDetails proves the gateway returns OpenRouter's
// reasoning details with the tool call they belong to when it runs the tool itself. A
// model whose reasoning is signed refuses the next round without them.
func TestGatewayToolLoopReturnsReasoningDetails(t *testing.T) {
	const call = `{"id":"c1","object":"chat.completion","created":1,"model":"provider-model","choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_details":%s,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"docs_lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`
	ensureResponseFallbackFixtures(t)
	_, executed := heliumMCPRegisterNamedProbe(t, "docs_lookup", nil)
	done, _ := chatToolAnswer("", "")
	options := chatToolOptions(channeltype.OpenRouter, `,"tools":[{"type":"docs_lookup"}]`, false)
	options.Rounds = []string{fmt.Sprintf(call, openRouterReasoning), done}
	run := runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.EqualValues(t, 1, executed.Load())
	require.EqualValues(t, 2, run.Calls)
	require.Contains(t, run.Last, `"reasoning_details":`+openRouterReasoning)
}
