package controller

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// toolLoopProtocols are the client formats every tool loop is driven through.
var toolLoopProtocols = []string{"chat", "responses", "messages"}

const (
	// toolLoopCallID is the call identity the client replays in round two.
	toolLoopCallID = "call_weather1"
	// toolLoopThought is the assistant reasoning the client replays in round two.
	toolLoopThought = "The user wants the weather."
	// toolLoopSchema is the parameter schema of the caller's tool.
	toolLoopSchema = `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`
)

// toolLoopRun is one client request of a tool loop against a provider fixture.
type toolLoopRun struct {
	channel  int
	model    string
	config   model.ChannelConfig
	protocol string
	stream   bool
	// second sends the round that replays the tool call and its result.
	second bool
	// thought replays assistant reasoning with the tool call.
	thought bool
	// choice is the raw tool_choice of the protocol; empty omits it.
	choice string
	// body, when set, replaces the generated client body.
	body string
	// base is the channel base URL; empty uses the fixture URL. The fixture answers
	// every host, so a provider host can be stated.
	base string
	// key is the channel credential; empty uses the shared fixture key.
	key   string
	reply func(r *http.Request, body map[string]any) legacyWireReply
}

// toolLoopOutcome is what one tool loop request produced.
type toolLoopOutcome struct {
	apiErr   *relaymodel.ErrorWithStatusCode
	writer   *httptest.ResponseRecorder
	requests []legacyWireRequest
	// wire is the decoded body of the last provider request.
	wire   map[string]any
	charge int64
}

// toolLoopClientBody renders the client request of one round. The Chat history is
// what the gateway's own Chat answer looks like when a client replays it: the
// tool-call message has no content. Parameters: run selects protocol and round.
// Returns: the endpoint path and the JSON body.
func toolLoopClientBody(run toolLoopRun) (string, string) {
	const description = `"description":"Get the weather"`
	arguments := `"{\"city\":\"Paris\"}"`
	tail := ""
	if run.stream {
		tail += `,"stream":true`
	}
	if run.choice != "" {
		tail += `,"tool_choice":` + run.choice
	}
	switch run.protocol {
	case "responses":
		input := `{"type":"message","role":"user","content":[{"type":"input_text","text":"Weather in Paris?"}]}`
		if run.second {
			if run.thought {
				input += `,{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"` + toolLoopThought + `"}]}`
			}
			input += `,{"type":"function_call","call_id":"` + toolLoopCallID + `","name":"get_weather","arguments":` + arguments + `}` +
				`,{"type":"function_call_output","call_id":"` + toolLoopCallID + `","output":"sunny"}`
		}
		return "/v1/responses", `{"model":"` + run.model + `","input":[` + input + `],"max_output_tokens":64,"tools":[{"type":"function","name":"get_weather",` + description + `,"parameters":` + toolLoopSchema + `}]` + tail + `}`
	case "messages":
		messages := `{"role":"user","content":"Weather in Paris?"}`
		if run.second {
			blocks := ""
			if run.thought {
				blocks = `{"type":"thinking","thinking":"` + toolLoopThought + `","signature":""},`
			}
			messages += `,{"role":"assistant","content":[` + blocks + `{"type":"tool_use","id":"` + toolLoopCallID + `","name":"get_weather","input":{"city":"Paris"}}]}` +
				`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + toolLoopCallID + `","content":"sunny"}]}`
		}
		return "/v1/messages", `{"model":"` + run.model + `","messages":[` + messages + `],"max_tokens":64,"tools":[{"name":"get_weather",` + description + `,"input_schema":` + toolLoopSchema + `}]` + tail + `}`
	default:
		messages := `{"role":"user","content":"Weather in Paris?"}`
		if run.second {
			thought := ""
			if run.thought {
				thought = `"reasoning":"` + toolLoopThought + `",`
			}
			messages += `,{"role":"assistant",` + thought + `"tool_calls":[{"id":"` + toolLoopCallID + `","type":"function","function":{"name":"get_weather","arguments":` + arguments + `}}]}` +
				`,{"role":"tool","tool_call_id":"` + toolLoopCallID + `","content":"sunny"}`
		}
		return "/v1/chat/completions", `{"model":"` + run.model + `","messages":[` + messages + `],"max_tokens":64,"tools":[{"type":"function","function":{"name":"get_weather",` + description + `,"parameters":` + toolLoopSchema + `}}]` + tail + `}`
	}
}

// runToolLoop relays one tool loop request through the production helper of its
// protocol. Every input token costs 2 quota and every output token 6. Parameters:
// t owns assertions and run is the request. Returns: the outcome and its ledger.
func runToolLoop(t *testing.T, run toolLoopRun) toolLoopOutcome {
	t.Helper()
	const balance = int64(1_000_000)
	xaiVideoSetup(t, balance, false)
	upstream := newLegacyWireUpstream(t, func(*http.Request) legacyWireReply { return legacyWireReply{Status: http.StatusTeapot} })
	upstream.server.Config.Handler = toolLoopHandler(upstream, run.reply)
	path, body := toolLoopClientBody(run)
	if run.body != "" {
		body = run.body
	}
	tariff := legacyClaudeTariff
	base := run.base
	if base == "" {
		base = upstream.server.URL
	}
	c, writer, requestID := protocolContext(t, run.channel, run.model, path, body, base, balance, 1, false, &tariff)
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.RequestModel, run.model)
	c.Set(ctxkey.Config, run.config)
	if run.key != "" {
		c.Request.Header.Set("Authorization", "Bearer "+run.key)
	}
	clearNativeSettledLedger(t, requestID)

	apiErr := relayLyriaProtocol(c, run.protocol)
	drainCriticalTasks(t)
	out := toolLoopOutcome{apiErr: apiErr, writer: writer, requests: upstream.recorded(), charge: balance - reloadUserQuota(t)}
	if len(out.requests) > 0 {
		require.NoError(t, json.Unmarshal([]byte(out.requests[len(out.requests)-1].Body), &out.wire))
	}
	if apiErr == nil {
		logQuota, costQuota := tariffRequestLedger(t, requestID)
		require.Equal(t, out.charge, logQuota, "the consume log must record the balance delta")
		require.Equal(t, out.charge, costQuota, "the request cost must record the balance delta")
	}
	return out
}

// toolLoopHandler records every provider request and answers it with reply, which
// also sees the decoded body. Parameters: upstream records and reply answers.
// Returns: the HTTP handler of the fixture server.
func toolLoopHandler(upstream *legacyWireUpstream, reply func(*http.Request, map[string]any) legacyWireReply) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		upstream.mu.Lock()
		upstream.requests = append(upstream.requests, legacyWireRequest{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Body: string(raw), Header: r.Header.Clone()})
		upstream.mu.Unlock()
		answer := reply(r, body)
		if answer.Status == 0 {
			answer.Status = http.StatusOK
		}
		w.Header().Set("Content-Type", answer.ContentType)
		if answer.Truncate {
			w.Header().Set("Content-Length", "1048576")
		}
		w.WriteHeader(answer.Status)
		_, _ = w.Write([]byte(answer.Body))
		if answer.Truncate {
			w.(http.Flusher).Flush() // the client gets the bytes before the abort
			panic(http.ErrAbortHandler)
		}
	})
}

// toolLoopAnswer is the client-visible content of one answer in any format.
type toolLoopAnswer struct {
	text, thought string
	// calls maps tool names to their joined argument text.
	calls  map[string]string
	ids    []string
	finish string
}

// parseToolLoopAnswer decodes the client output of one protocol. Parameters: t owns
// assertions, protocol and stream select the format, and raw is the client body.
// Returns: the visible text, reasoning, tool calls and the finish reason.
func parseToolLoopAnswer(t *testing.T, protocol string, stream bool, raw string) toolLoopAnswer {
	t.Helper()
	switch {
	case protocol == "messages" && stream:
		return parseToolLoopClaudeStream(t, raw)
	case protocol == "messages":
		return parseToolLoopClaude(t, raw)
	case protocol == "responses":
		return parseToolLoopResponses(t, stream, raw)
	default:
		return parseToolLoopChat(t, stream, raw)
	}
}

// toolLoopSSE splits an SSE body into its decoded data events. Parameters: t owns
// assertions and raw is the body. Returns: the events and whether [DONE] was sent.
func toolLoopSSE(t *testing.T, raw string) ([]map[string]any, bool) {
	t.Helper()
	var events []map[string]any
	done := false
	scanner := bufio.NewScanner(strings.NewReader(raw))
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		payload, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "[DONE]" {
			done = true
			continue
		}
		require.False(t, done, "nothing follows [DONE]: %s", raw)
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(payload), &event), "SSE data is JSON: %q", payload)
		events = append(events, event)
	}
	require.NoError(t, scanner.Err())
	return events, done
}

// parseToolLoopChat decodes Chat Completions output. Parameters: t owns
// assertions, stream selects SSE and raw is the body. Returns: the answer.
func parseToolLoopChat(t *testing.T, stream bool, raw string) toolLoopAnswer {
	t.Helper()
	answer := toolLoopAnswer{calls: map[string]string{}}
	var chunks []map[string]any
	member := "message"
	if stream {
		member = "delta"
		var done bool
		chunks, done = toolLoopSSE(t, raw)
		require.True(t, done, "a Chat stream ends with [DONE]: %s", raw)
	} else {
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &body), raw)
		chunks = append(chunks, body)
	}
	names := map[float64]string{}
	for _, chunk := range chunks {
		choices, _ := chunk["choices"].([]any)
		for _, rawChoice := range choices {
			choice := rawChoice.(map[string]any)
			if reason, _ := choice["finish_reason"].(string); reason != "" {
				answer.finish = reason
			}
			message, _ := choice[member].(map[string]any)
			text, _ := message["content"].(string)
			answer.text += text
			thought, _ := message["reasoning"].(string)
			native, _ := message["reasoning_content"].(string) // what native handlers send
			answer.thought += thought + native
			calls, _ := message["tool_calls"].([]any)
			for position, rawCall := range calls {
				call := rawCall.(map[string]any)
				index, indexed := call["index"].(float64)
				if stream {
					require.True(t, indexed, "a streamed tool call states its index: %v", call)
				} else {
					index = float64(position)
				}
				function, _ := call["function"].(map[string]any)
				if name, _ := function["name"].(string); name != "" {
					names[index] = name
				}
				if id, _ := call["id"].(string); id != "" {
					answer.ids = append(answer.ids, id)
				}
				arguments, _ := function["arguments"].(string)
				answer.calls[names[index]] += arguments
			}
		}
	}
	return answer
}

// parseToolLoopResponses decodes Responses output from its complete response
// object. Parameters: t owns assertions, stream selects SSE and raw is the body.
// Returns: the answer; finish is the response status.
func parseToolLoopResponses(t *testing.T, stream bool, raw string) toolLoopAnswer {
	t.Helper()
	answer := toolLoopAnswer{calls: map[string]string{}}
	var body map[string]any
	if stream {
		events, _ := toolLoopSSE(t, raw)
		require.NotEmpty(t, events, raw)
		for _, event := range events {
			if response, ok := event["response"].(map[string]any); ok {
				body = response
			}
		}
	} else {
		require.NoError(t, json.Unmarshal([]byte(raw), &body), raw)
	}
	answer.finish, _ = body["status"].(string)
	output, _ := body["output"].([]any)
	for _, rawItem := range output {
		item := rawItem.(map[string]any)
		switch item["type"] {
		case "message":
			for _, rawPart := range item["content"].([]any) {
				text, _ := rawPart.(map[string]any)["text"].(string)
				answer.text += text
			}
		case "reasoning":
			summary, _ := item["summary"].([]any)
			for _, rawPart := range summary {
				text, _ := rawPart.(map[string]any)["text"].(string)
				answer.thought += text
			}
		case "function_call":
			answer.ids = append(answer.ids, item["call_id"].(string))
			answer.calls[item["name"].(string)] += item["arguments"].(string)
		}
	}
	return answer
}

// parseToolLoopClaude decodes one Claude message. Parameters: t owns assertions and
// raw is the body. Returns: the answer; finish is the stop reason.
func parseToolLoopClaude(t *testing.T, raw string) toolLoopAnswer {
	t.Helper()
	answer := toolLoopAnswer{calls: map[string]string{}}
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &body), raw)
	require.Equal(t, "message", body["type"], raw)
	answer.finish, _ = body["stop_reason"].(string)
	blocks, _ := body["content"].([]any)
	for _, rawBlock := range blocks {
		block := rawBlock.(map[string]any)
		switch block["type"] {
		case "text":
			answer.text += block["text"].(string)
		case "thinking":
			answer.thought += block["thinking"].(string)
		case "tool_use":
			encoded, err := json.Marshal(block["input"])
			require.NoError(t, err)
			answer.ids = append(answer.ids, block["id"].(string))
			answer.calls[block["name"].(string)] += string(encoded)
		}
	}
	return answer
}

// parseToolLoopClaudeStream decodes a Claude Messages stream. Parameters: t owns
// assertions and raw is the SSE body. Returns: the answer; finish is the stop reason.
func parseToolLoopClaudeStream(t *testing.T, raw string) toolLoopAnswer {
	t.Helper()
	answer := toolLoopAnswer{calls: map[string]string{}}
	names := map[any]string{}
	events := parseClaudeSSE(t, raw)
	require.NotEmpty(t, events, raw)
	require.Equal(t, "message_stop", events[len(events)-1].Event, raw)
	for _, event := range events {
		switch event.Event {
		case "content_block_start":
			block := event.Data["content_block"].(map[string]any)
			if block["type"] == "tool_use" {
				names[event.Data["index"]] = block["name"].(string)
				answer.ids = append(answer.ids, block["id"].(string))
			}
		case "content_block_delta":
			delta := event.Data["delta"].(map[string]any)
			text, _ := delta["text"].(string)
			answer.text += text
			thought, _ := delta["thinking"].(string)
			answer.thought += thought
			if partial, ok := delta["partial_json"].(string); ok {
				answer.calls[names[event.Data["index"]]] += partial
			}
		case "message_delta":
			delta := event.Data["delta"].(map[string]any)
			if reason, ok := delta["stop_reason"].(string); ok {
				answer.finish = reason
			}
		}
	}
	return answer
}

// requireToolLoopCall asserts that the client received exactly the get_weather call
// for Paris. Parameters: t owns assertions, protocol names the format and answer is
// the decoded client output.
func requireToolLoopCall(t *testing.T, protocol string, answer toolLoopAnswer) {
	t.Helper()
	require.Len(t, answer.calls, 1, "one tool call reaches the client: %+v", answer)
	require.JSONEq(t, `{"city":"Paris"}`, answer.calls["get_weather"])
	require.Len(t, answer.ids, 1, "the call has one identity")
	require.NotEmpty(t, answer.ids[0])
	require.Equal(t, map[string]string{"chat": "tool_calls", "responses": "completed", "messages": "tool_use"}[protocol], answer.finish)
}

// openAIToolCallReply is an OpenAI-compatible tool call answer that reports 11
// input and 2 output tokens. Parameters: stream selects SSE. Returns: the reply.
func openAIToolCallReply(stream bool) legacyWireReply {
	if stream {
		return legacyWireReply{ContentType: "text/event-stream", Body: `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"` + toolLoopCallID + `","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}

data: [DONE]

`}
	}
	return legacyWireReply{ContentType: "application/json", Body: `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"` + toolLoopCallID + `","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}`}
}

// openAITextReply is an OpenAI-compatible answer of the text "ack" that reports 11
// input and 2 output tokens. Parameters: stream selects SSE. Returns: the reply.
func openAITextReply(stream bool) legacyWireReply {
	if stream {
		return legacyWireReply{ContentType: "text/event-stream", Body: `data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ack"},"finish_reason":null}]}

data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}

data: [DONE]

`}
	}
	return legacyWireReply{ContentType: "application/json", Body: `{"id":"c2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ack"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}`}
}

// openAIWireError is an OpenAI-shaped provider refusal. Parameters: message is the
// provider text. Returns: a 400 reply.
func openAIWireError(message string) legacyWireReply {
	encoded, _ := json.Marshal(message)
	return legacyWireReply{Status: http.StatusBadRequest, ContentType: "application/json", Body: `{"error":{"message":` + string(encoded) + `,"type":"invalid_request_error"}}`}
}

// wireMessages returns the messages of a decoded Chat body. Parameters: body is the
// provider request. Returns: the message objects.
func wireMessages(body map[string]any) []map[string]any {
	list, _ := body["messages"].([]any)
	messages := make([]map[string]any, 0, len(list))
	for _, raw := range list {
		if message, ok := raw.(map[string]any); ok {
			messages = append(messages, message)
		}
	}
	return messages
}
