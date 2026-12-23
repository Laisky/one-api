package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// openRouterClaudeOptions describes a request for a Claude model of OpenRouter.
// Parameters: path is the caller's API, fields extend its body, starting with a comma,
// and stream asks for a stream. Returns: the options with a price of one quota for a
// token, 0.1 for a cache read, 1.25 for a five-minute write and 2 for an hour.
func openRouterClaudeOptions(path, fields string, stream bool) hostedHTTPOptions {
	const name = "anthropic/claude-haiku-5.5"
	input := `"messages":[{"role":"user","content":"hello"}],"max_tokens":64`
	if path == "/v1/responses" {
		input = `"input":"hello","max_output_tokens":64`
	}
	return hostedHTTPOptions{
		Path: path, Channel: channeltype.OpenRouter, Model: name, Unmapped: true, Stream: stream,
		Body:  fmt.Sprintf(`{"model":%q,%s,"stream":%t%s}`, name, input, stream, fields),
		Price: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1, CachedInputRatio: 0.1, CacheWrite5mRatio: 1.25, CacheWrite1hRatio: 2},
	}
}

// TestOpenRouterClaudeCacheIsChargedOnce proves that the cache reads and writes of a
// Claude model on OpenRouter are not charged a second time as plain input, in every
// API format, because OpenRouter's prompt_tokens includes them, and that OpenRouter's
// own cost stays the lower limit.
func TestOpenRouterClaudeCacheIsChargedOnce(t *testing.T) {
	const (
		usage = `,"prompt_tokens_details":{"cached_tokens":%d,"cache_write_tokens":%d},"cost":%s`
		// 100 output tokens and 1,000 input tokens at the prices of the options.
		output = 100
	)
	for name, tc := range map[string]struct {
		read, write int
		cost        string
		charge      int64
	}{
		"write": {write: 900, cost: "0.000001", charge: output + 100 + 1125},
		"read":  {read: 900, cost: "0.000001", charge: output + 100 + 90},
		"both":  {read: 500, write: 400, cost: "0.000001", charge: output + 100 + 50 + 500},
		"none":  {cost: "0.000001", charge: output + 1000},
		// An hour's write costs more than the counter without a lifetime shows.
		"cost_above_price": {write: 900, cost: "0.004", charge: 2000},
	} {
		for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s%s/stream=%t", name, path, stream), func(t *testing.T) {
					options := openRouterClaudeOptions(path, "", stream)
					options.Response, options.Events = chatToolAnswer("", fmt.Sprintf(usage, tc.read, tc.write, tc.cost))
					run := runHostedHTTP(t, options)
					require.Nil(t, run.Err, fmt.Sprint(run.Err))
					require.Equal(t, tc.charge, run.Charge)
					if path == "/v1/messages" && tc.read > 0 && tc.write > 0 {
						require.Contains(t, run.Reply, `"input_tokens":100`)
						require.Contains(t, run.Reply, `"cache_read_input_tokens":500`)
						require.Contains(t, run.Reply, `"cache_creation_input_tokens":400`)
					}
				})
			}
		}
	}
}

// claudeCacheControlBody is a Messages request with a cache breakpoint in every place
// Anthropic documents.
const claudeCacheControlBody = `{"model":"%s","max_tokens":64,
	"system":[{"type":"text","text":"Rule one."},{"type":"text","text":"Rule two.","cache_control":{"type":"ephemeral","ttl":"1h"}}],
	"tools":[{"name":"get_weather","description":"Weather","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],
	"messages":[
		{"role":"user","content":[{"type":"text","text":"Paris?","cache_control":{"type":"ephemeral"}}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"18 C","cache_control":{"type":"ephemeral"}}]}
	]%s}`

// TestClaudeCacheControlReachesOpenRouter proves that the cache breakpoints of a
// Messages request survive the conversion to Chat for OpenRouter, which accepts them,
// that the admission hold covers the dearer writes, and that no other
// OpenAI-compatible provider receives the field.
func TestClaudeCacheControlReachesOpenRouter(t *testing.T) {
	send := func(t *testing.T, channel int, body string) hostedHTTPRun {
		t.Helper()
		options := openRouterClaudeOptions("/v1/messages", "", false)
		options.Channel, options.Body = channel, body
		options.Response, _ = chatToolAnswer("", "")
		run := runHostedHTTP(t, options)
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		return run
	}
	body := fmt.Sprintf(claudeCacheControlBody, "anthropic/claude-haiku-5.5", "")
	var wire struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(send(t, channeltype.OpenRouter, body).Sent), &wire))
	require.Len(t, wire.Messages, 4)
	require.JSONEq(t, `{"role":"system","content":[{"type":"text","text":"Rule one."},{"type":"text","text":"Rule two.","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`, string(wire.Messages[0]))
	require.JSONEq(t, `{"role":"user","content":[{"type":"text","text":"Paris?","cache_control":{"type":"ephemeral"}}]}`, string(wire.Messages[1]))
	require.JSONEq(t, `{"role":"tool","tool_call_id":"toolu_1","content":[{"type":"text","text":"18 C","cache_control":{"type":"ephemeral"}}]}`, string(wire.Messages[3]))
	require.Len(t, wire.Tools, 1)
	require.Contains(t, string(wire.Tools[0]), `"cache_control":{"type":"ephemeral","ttl":"1h"}`)

	require.NotContains(t, send(t, channeltype.OpenAICompatible, body).Sent, "cache_control")

	t.Run("without_breakpoints", func(t *testing.T) {
		plain := strings.NewReplacer(`,"cache_control":{"type":"ephemeral","ttl":"1h"}`, "", `,"cache_control":{"type":"ephemeral"}`, "").Replace(body)
		require.NoError(t, json.Unmarshal([]byte(send(t, channeltype.OpenRouter, plain).Sent), &wire))
		require.JSONEq(t, `{"role":"system","content":"Rule one.\nRule two."}`, string(wire.Messages[0]))
		require.JSONEq(t, `{"role":"tool","tool_call_id":"toolu_1","content":"18 C"}`, string(wire.Messages[3]))
	})
	t.Run("inside_tool_result", func(t *testing.T) {
		nested := strings.Replace(body, `"content":"18 C","cache_control":{"type":"ephemeral"}`, `"content":[{"type":"text","text":"18 C","cache_control":{"type":"ephemeral"}}]`, 1)
		require.NotEqual(t, body, nested)
		require.NoError(t, json.Unmarshal([]byte(send(t, channeltype.OpenRouter, nested).Sent), &wire))
		require.JSONEq(t, `{"role":"tool","tool_call_id":"toolu_1","content":[{"type":"text","text":"18 C","cache_control":{"type":"ephemeral"}}]}`, string(wire.Messages[3]))
	})
	t.Run("automatic", func(t *testing.T) {
		// Automatic caching puts a breakpoint on the last block of the conversation.
		automatic := `{"model":"anthropic/claude-haiku-5.5","max_tokens":64,"cache_control":{"type":"ephemeral"},"messages":[{"role":"user","content":"First"},{"role":"assistant","content":"Yes?"},{"role":"user","content":"Second"}]}`
		require.NoError(t, json.Unmarshal([]byte(send(t, channeltype.OpenRouter, automatic).Sent), &wire))
		require.JSONEq(t, `{"role":"user","content":"First"}`, string(wire.Messages[0]))
		require.JSONEq(t, `{"role":"user","content":[{"type":"text","text":"Second","cache_control":{"type":"ephemeral"}}]}`, string(wire.Messages[2]))
		require.NotContains(t, send(t, channeltype.OpenAICompatible, automatic).Sent, "cache_control")
	})
	t.Run("hold", func(t *testing.T) {
		long := strings.Repeat("word ", 4000)
		request := func(control string) string {
			return fmt.Sprintf(`{"model":"anthropic/claude-haiku-5.5","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":%q%s}]}]}`, long, control)
		}
		// needed returns the smallest balance, in steps of 1,000, that admits the request.
		needed := func(body string) int64 {
			for balance := int64(1000); balance < 60_000; balance += 1000 {
				options := openRouterClaudeOptions("/v1/messages", "", false)
				options.Body, options.Balance = body, balance
				options.Response, _ = chatToolAnswer("", "")
				if run := runHostedHTTP(t, options); run.Err == nil {
					return balance
				}
			}
			return 0
		}
		plain, cached := needed(request("")), needed(request(`,"cache_control":{"type":"ephemeral","ttl":"1h"}`))
		require.Positive(t, plain)
		require.GreaterOrEqual(t, cached, plain*19/10, "an hour's cache write costs twice the input price")
	})
}
