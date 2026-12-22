package router

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// e2eKind is a kind of channel that serves the shared test model.
type e2eKind struct {
	name    string
	channel e2eChannel
}

// e2eKinds returns channels whose providers have different wires: OpenAI's Responses API,
// Chat Completions, Claude Messages, Gemini, and the native APIs of Cohere and Ollama. The
// client names gpt-4o-mini, which most of them map to their own model. It takes no parameters.
func e2eKinds() []e2eKind {
	kind := func(name string, kind int, base, served string) e2eKind {
		return e2eKind{name, e2eChannel{Type: kind, BaseURL: base, Models: e2eMiniModel, ModelMapping: `{"` + e2eMiniModel + `":"` + served + `"}`,
			ModelConfigs: `{"` + e2eMiniModel + `":{"ratio":1,"completion_ratio":2},"` + served + `":{"ratio":1,"completion_ratio":2}}`}}
	}
	return []e2eKind{
		kind("openai", channeltype.OpenAI, "", e2eMiniModel),
		kind("openai_custom_base", channeltype.OpenAI, e2eOpenAIProxyBase, e2eMiniModel),
		kind("groq", channeltype.Groq, "https://api.groq.com/openai", "llama-3.3-70b-versatile"),
		kind("deepseek", channeltype.DeepSeek, "https://api.deepseek.com", "deepseek-chat"),
		kind("anthropic", channeltype.Anthropic, "https://api.anthropic.com", "claude-haiku-4-5"),
		kind("gemini", channeltype.Gemini, "https://generativelanguage.googleapis.com", "gemini-2.5-flash"),
		kind("cohere", channeltype.Cohere, "https://api.cohere.com", "command-r7b-12-2024"),
		kind("ollama", channeltype.Ollama, "https://ollama.fixture.invalid", "llama3"),
	}
}

// e2eKindSuccess answers "ack" for 10 input and 3 output tokens on the wire of the call.
// Parameters: call is the provider request.
func e2eKindSuccess(call e2eCall) e2eReply {
	reply := func(stream bool, whole, events string) e2eReply {
		if stream {
			return e2eStreamReply(events)
		}
		return e2eReply{Body: whole}
	}
	switch {
	case strings.HasSuffix(call.Path, "/messages"):
		const start = `{"id":"msg_e2e","type":"message","role":"assistant","model":"claude-haiku-4-5",`
		return reply(call.Stream(), start+`"content":[{"type":"text","text":"ack"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":3}}`,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":"+start+"\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"+
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ack\"}}\n\n"+
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	case strings.Contains(call.Path, "enerateContent"):
		const answer = `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ack"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}`
		return reply(strings.Contains(call.Path, "stream"), answer, "data: "+answer+"\n\n")
	case strings.HasSuffix(call.Path, "/v2/chat"):
		streams := e2eNativeStreams()
		return reply(call.Stream(), `{"id":"m","finish_reason":"COMPLETE","message":{"role":"assistant","content":[{"type":"text","text":"ack"}]},"usage":{"billed_units":{"input_tokens":10,"output_tokens":3},"tokens":{"input_tokens":10,"output_tokens":3}}}`,
			streams[len(streams)-1].text+streams[len(streams)-1].end)
	case strings.HasSuffix(call.Path, "/api/chat"):
		if call.Stream() {
			ollama := e2eNativeStreams()[0]
			return e2eReply{ContentType: ollama.contentType, Body: ollama.text + ollama.end}
		}
		return e2eReply{Body: `{"model":"llama3","message":{"role":"assistant","content":"ack"},"done":true,"done_reason":"stop","prompt_eval_count":10,"eval_count":3}`}
	}
	return e2eSuccess(call, e2eMiniModel, "", e2eUsage{Input: 10, Output: 3})
}

// e2eVolatile matches the generated identifiers and times of an answer.
var e2eVolatile = regexp.MustCompile(`(resp|msg|chatcmpl|toolu|rs|fc|item)[-_][A-Za-z0-9:_-]+|"(created|created_at|completed_at)":[0-9.]+`)

// e2eKindRun is what one request looked like to the last channel and to the client.
type e2eKindRun struct {
	path, wire, answer string
	code               int
	charge             int64
}

// runE2EKinds sends one request through the channels in order; all but the last fail with a
// provider error. Parameters: t owns the fixture, protocol and stream select the request.
func runE2EKinds(t *testing.T, protocol string, stream bool, kinds ...e2eKind) e2eKindRun {
	t.Helper()
	var channels []e2eChannel
	for i, kind := range kinds {
		channel := kind.channel
		channel.ID, channel.Key, channel.Priority = 939821+i, e2eNativeKey, int64(100-i)
		channels = append(channels, channel)
	}
	calls := 0
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		if calls++; calls < len(kinds) {
			return e2eReply{Status: http.StatusInternalServerError, Body: `{"error":{"message":"e2e provider failure","type":"server_error","code":"server_error"}}`}
		}
		return e2eKindSuccess(call)
	}, channels...)
	before := env.ledger(t)
	tool := `{"type":"function","function":{"name":"look","description":"d","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}`
	extra := `,"tools":[` + tool + `]`
	switch protocol {
	case e2eResponses:
		extra = `,"instructions":"Be brief.","tools":[{"type":"function","name":"look","description":"d","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]`
	case e2eMessages:
		extra = `,"system":"Be brief.","tools":[{"name":"look","description":"d","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}]`
	}
	path, body := e2eClientRequest(protocol, e2eMiniModel, stream, `,"temperature":0.5`+extra)
	res := env.post(t, path, body)
	require.Len(t, env.upstream.calls, len(kinds), "one call per channel; body=%s", res.Body)
	last := env.upstream.calls[len(kinds)-1]
	return e2eKindRun{path: last.Path, wire: string(last.Raw), code: res.Code, answer: e2eVolatile.ReplaceAllString(res.Body, "X"),
		charge: before.UserQuota - env.ledger(t).UserQuota}
}

// TestE2ERetryOnAnotherKindOfChannel checks that a failed attempt leaves nothing behind for
// the next channel, whatever API its provider has: that channel receives the same request,
// and the client the same answer for the same charge, as if it had been the only one.
func TestE2ERetryOnAnotherKindOfChannel(t *testing.T) {
	for _, protocol := range e2eProtocols {
		for _, stream := range []bool{false, true} {
			for _, second := range e2eKinds() {
				name := protocol + "/"
				if stream {
					name += "stream/"
				}
				var alone e2eKindRun
				t.Run(name+second.name, func(t *testing.T) {
					alone = runE2EKinds(t, protocol, stream, second)
					require.Equal(t, http.StatusOK, alone.code, "body=%s", alone.answer)
					require.Contains(t, alone.answer, "ack")
					require.EqualValues(t, 10+3*2, alone.charge)
				})
				for _, first := range e2eKinds() {
					t.Run(name+first.name+"_to_"+second.name, func(t *testing.T) {
						require.Equal(t, alone, runE2EKinds(t, protocol, stream, first, second))
					})
				}
			}
		}
	}
}

// TestE2ERerankRetry checks that a rerank request reaches the next channel when Cohere or
// Jina fails: an error that the provider reported is free, and a lost connection costs the
// reservation of that attempt once, as a labelled estimate.
func TestE2ERerankRetry(t *testing.T) {
	const cohereModel, jinaModel = "rerank-v3.5", "jina-reranker-v3.5"
	channel := func(id, kind int, base, served string) e2eChannel {
		return e2eChannel{ID: id, Type: kind, Key: e2eNativeKey, BaseURL: base, Models: "rank", ModelMapping: `{"rank":"` + served + `"}`}
	}
	cohere := channel(939841, channeltype.Cohere, "https://api.cohere.com", cohereModel)
	jina := channel(939842, channeltype.Jina, "https://api.jina.ai", jinaModel)
	failures := map[string]func() e2eReply{
		"provider_error": func() e2eReply {
			return e2eReply{Status: http.StatusServiceUnavailable, Body: `{"message":"overloaded","detail":"overloaded"}`}
		},
		"connection_lost": e2eDropConnection,
	}
	for name, fail := range failures {
		for _, order := range [][]e2eChannel{{cohere, jina}, {jina, cohere}} {
			first, second := order[0], order[1]
			first.Priority, second.Priority = 10, 5
			t.Run(fmt.Sprintf("%s/first=%d", name, first.ID), func(t *testing.T) {
				env := newE2EEnv(t, func(call e2eCall) e2eReply {
					if (call.Host == "api.cohere.com") == (first.ID == cohere.ID) {
						return fail()
					}
					if call.Host == "api.cohere.com" {
						return e2eReply{Body: `{"id":"r","results":[{"index":0,"relevance_score":0.9}],"meta":{"billed_units":{"search_units":1}}}`}
					}
					return e2eReply{Body: `{"model":"` + jinaModel + `","results":[{"index":0,"relevance_score":0.9}],"usage":{"total_tokens":4321}}`}
				}, first, second)
				before := env.ledger(t)
				res := env.post(t, "/v1/rerank", `{"model":"rank","query":"q","documents":["one","two"]}`)
				require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
				require.Contains(t, res.Body, "relevance_score")
				require.Len(t, env.upstream.calls, 2)
				answer := int64(1000) // one Cohere search at 2 USD per thousand
				if second.ID == jina.ID {
					answer = 109 // 4321 tokens at 0.05 USD per million
				}
				run := e2eRetryRun{env: env, res: res, before: before}
				if name == "provider_error" {
					run.requireAttempts(t, []int64{answer}, []int{second.ID}, []string{""})
					return
				}
				hold := before.UserQuota - env.upstream.calls[0].UserQuota
				require.Positive(t, hold)
				run.requireAttempts(t, []int64{hold, answer}, []int{first.ID, second.ID}, []string{"abandoned_attempt_connection_lost", ""})
			})
		}
	}
}
