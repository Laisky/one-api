package openai_compatible

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/common/claudeconformance"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// claudeToolOutcome is what a Claude client observes for the single tool call
// of a converted response: the decoded tool_use input and stop_reason, or a
// failure (an error response or an error stream event).
type claudeToolOutcome struct {
	Failed     bool
	Input      string
	StopReason string
}

// claudeToolArgumentCase is one upstream tool-call argument text.
type claudeToolArgumentCase struct {
	name      string
	args      string
	truncated bool
}

// claudeToolArgumentCases lists well-formed, empty, and malformed argument
// texts an OpenAI-family upstream can emit for one function call.
func claudeToolArgumentCases() []claudeToolArgumentCase {
	return []claudeToolArgumentCase{
		{name: "object", args: `{"path":"a.go","content":"package a"}`},
		{name: "empty", args: ``},
		{name: "whitespace", args: "  \n"},
		{name: "null", args: `null`},
		{name: "double_encoded_object", args: `"{\"path\":\"a.go\"}"`},
		{name: "invalid_text", args: `not json at all`},
		{name: "array", args: `[1,2]`},
		{name: "scalar", args: `42`},
		{name: "plain_string", args: `"a.go"`},
		{name: "trailing_comma", args: `{"path":"a.go",}`},
		{name: "single_quotes", args: `{'path': 'a.go'}`},
		{name: "two_objects", args: `{"a":1}{"b":2}`},
		{name: "truncated_by_max_tokens", args: `{"path":"a.go","content":"pack`, truncated: true},
		{name: "truncated_without_length", args: `{"path":"a.go","content":"pack`},
	}
}

// splitToolArguments splits args into two streamed fragments.
func splitToolArguments(args string) []string {
	if len(args) < 2 {
		return []string{args}
	}
	mid := len(args) / 2
	return []string{args[:mid], args[mid:]}
}

// mustJSONString renders s as a JSON string literal.
func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}

// chatToolCallBody renders a non-streaming Chat Completion with one tool call.
func chatToolCallBody(t *testing.T, tc claudeToolArgumentCase) string {
	finish := "tool_calls"
	if tc.truncated {
		finish = "length"
	}
	return fmt.Sprintf(`{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"edit","arguments":%s}}]},"finish_reason":%q}],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`,
		mustJSONString(t, tc.args), finish)
}

// chatToolCallStream renders a Chat Completions stream that delivers the same
// tool call as argument fragments.
func chatToolCallStream(t *testing.T, tc claudeToolArgumentCase) string {
	finish := "tool_calls"
	if tc.truncated {
		finish = "length"
	}
	lines := []string{`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"edit","arguments":""}}]}}]}`}
	for _, fragment := range splitToolArguments(tc.args) {
		lines = append(lines, fmt.Sprintf(`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, mustJSONString(t, fragment)))
	}
	lines = append(lines,
		fmt.Sprintf(`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":%q}],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`, finish),
		`data: [DONE]`)
	return strings.Join(lines, "\n\n") + "\n\n"
}

// responsesToolCallItem renders the function_call output item.
func responsesToolCallItem(t *testing.T, tc claudeToolArgumentCase) string {
	return fmt.Sprintf(`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"edit","status":"completed","arguments":%s}`, mustJSONString(t, tc.args))
}

// responsesToolCallResponse renders a terminal Responses object.
func responsesToolCallResponse(t *testing.T, tc claudeToolArgumentCase) string {
	status, incomplete := "completed", ""
	if tc.truncated {
		status, incomplete = "incomplete", `"incomplete_details":{"reason":"max_output_tokens"},`
	}
	return fmt.Sprintf(`{"id":"resp_1","object":"response","model":"m","status":%q,%s"output":[%s],"usage":{"input_tokens":5,"output_tokens":7,"total_tokens":12}}`,
		status, incomplete, responsesToolCallItem(t, tc))
}

// responsesToolCallStream renders a Responses stream that delivers the same
// function call as argument deltas followed by the done snapshots.
func responsesToolCallStream(t *testing.T, tc claudeToolArgumentCase) string {
	lines := []string{`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"edit","arguments":""}}`}
	for _, fragment := range splitToolArguments(tc.args) {
		lines = append(lines, fmt.Sprintf(`data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":%s}`, mustJSONString(t, fragment)))
	}
	terminal := "response.completed"
	if tc.truncated {
		terminal = "response.incomplete"
	}
	lines = append(lines,
		fmt.Sprintf(`data: {"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":%s}`, mustJSONString(t, tc.args)),
		fmt.Sprintf(`data: {"type":"response.output_item.done","output_index":0,"item":%s}`, responsesToolCallItem(t, tc)),
		fmt.Sprintf(`data: {"type":%q,"response":%s}`, terminal, responsesToolCallResponse(t, tc)))
	return strings.Join(lines, "\n\n") + "\n\n"
}

// convertNonStreamToolOutcome converts a buffered upstream body and returns
// what the Claude client observes.
func convertNonStreamToolOutcome(t *testing.T, body string) claudeToolOutcome {
	t.Helper()
	c, _ := newGinTestContext()
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
	converted, errResp := ConvertOpenAIResponseToClaudeResponse(c, resp)
	if errResp != nil {
		return claudeToolOutcome{Failed: true}
	}
	raw, err := io.ReadAll(converted.Body)
	require.NoError(t, err)
	msg := requireConformantClaudeMessage(t, raw)
	tools := msg.ToolUses()
	require.Len(t, tools, 1, string(raw))
	return claudeToolOutcome{Input: canonicalJSON(t, tools[0].Input), StopReason: msg.StopReason}
}

// convertStreamToolOutcome converts an upstream SSE body and returns what the
// Claude client observes.
func convertStreamToolOutcome(t *testing.T, body string) claudeToolOutcome {
	t.Helper()
	c, w := newGinTestContext()
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
	_, errResp := ConvertOpenAIStreamToClaudeSSE(c, resp, 5, "m")
	require.Nil(t, errResp)
	raw := w.Body.String()
	report := claudeconformance.ValidateStream([]byte(raw))
	if slices.Contains(report.Events, "error") {
		require.NotContains(t, report.Events, "message_stop", raw)
		return claudeToolOutcome{Failed: true}
	}
	msg := requireConformantClaudeStream(t, raw)
	tools := msg.ToolUses()
	require.Len(t, tools, 1, raw)
	return claudeToolOutcome{Input: canonicalJSON(t, tools[0].Input), StopReason: msg.StopReason}
}

// canonicalJSON re-encodes a JSON object so equal objects compare equal.
func canonicalJSON(t *testing.T, raw string) string {
	t.Helper()
	var v map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &v), raw)
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// TestClaudeToolInputConsistentAcrossStreamingModes converts the same upstream
// tool call through the buffered and streamed Chat Completions and Responses
// paths and requires every path to give the Claude client the same outcome: a
// JSON-object tool input that keeps the arguments when they are a JSON object,
// {} only when the upstream sent no arguments, and never a silently emptied
// input for nonempty malformed arguments.
func TestClaudeToolInputConsistentAcrossStreamingModes(t *testing.T) {
	t.Parallel()
	for _, tc := range claudeToolArgumentCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outcomes := map[string]claudeToolOutcome{
				"chat_buffered":      convertNonStreamToolOutcome(t, chatToolCallBody(t, tc)),
				"chat_stream":        convertStreamToolOutcome(t, chatToolCallStream(t, tc)),
				"responses_buffered": convertNonStreamToolOutcome(t, responsesToolCallResponse(t, tc)),
				"responses_stream":   convertStreamToolOutcome(t, responsesToolCallStream(t, tc)),
			}
			want := outcomes["chat_buffered"]
			for path, got := range outcomes {
				require.Equal(t, want, got, "%s disagrees with chat_buffered", path)
			}
			trimmed := strings.TrimSpace(tc.args)
			if trimmed != "" && trimmed != "null" && !want.Failed {
				require.NotEqual(t, `{}`, want.Input, "nonempty arguments %q were silently replaced by {}", tc.args)
			}
		})
	}
}

// TestClaudeStreamToolInputPartialDelivery covers tool calls whose arguments
// arrive in pieces, interleaved, or not at all before the stream ends: input
// reaches the client only once a block completes, as one normalized object.
func TestClaudeStreamToolInputPartialDelivery(t *testing.T) {
	t.Parallel()
	chatFragment := func(index int, id, name, args string) string {
		return fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":%q,"function":{"name":%q,"arguments":%s}}]}}]}`,
			index, id, name, mustJSONString(t, args))
	}
	byteFragments := func(args string) []string {
		lines := []string{chatFragment(0, "call_1", "edit", "")}
		for _, b := range []byte(args) {
			lines = append(lines, chatFragment(0, "", "", string(b)))
		}
		return lines
	}

	t.Run("one_byte_fragments_arrive_as_one_object", func(t *testing.T) {
		t.Parallel()
		lines := append(byteFragments(`{"path":"a.go","content":"package a\n"}`), `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, `data: [DONE]`)
		out := convertClaudeStreamForTest(t, lines...)
		require.Equal(t, 1, strings.Count(out, `"input_json_delta"`), out)
		msg := requireConformantClaudeStream(t, out)
		require.JSONEq(t, `{"path":"a.go","content":"package a\n"}`, msg.ToolUses()[0].Input)
	})

	t.Run("interleaved_parallel_calls_normalize_independently", func(t *testing.T) {
		t.Parallel()
		out := convertClaudeStreamForTest(t,
			chatFragment(0, "call_a", "read", `{"path":`),
			chatFragment(1, "call_b", "write", `{"path":"b.go",`),
			chatFragment(0, "", "", `"a.go"}`),
			chatFragment(1, "", "", `"content":"pack`),
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
			`data: [DONE]`)
		msg := requireConformantClaudeStream(t, out)
		tools := msg.ToolUses()
		require.Len(t, tools, 2)
		require.JSONEq(t, `{"path":"a.go"}`, tools[0].Input)
		require.JSONEq(t, `{"INVALID_JSON":"{\"path\":\"b.go\",\"content\":\"pack"}`, tools[1].Input)
		require.Equal(t, "max_tokens", msg.StopReason)
	})

	t.Run("chat_drop_mid_arguments_delivers_no_input", func(t *testing.T) {
		t.Parallel()
		out := convertClaudeStreamForTest(t, byteFragments(`{"path":"a.go","content":"pa`)...)
		require.NotContains(t, out, "input_json_delta")
		require.NotContains(t, out, "message_stop")
	})

	t.Run("responses_failure_mid_arguments_delivers_no_input", func(t *testing.T) {
		t.Parallel()
		out := convertClaudeStreamForTest(t,
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"edit","arguments":""}}`,
			`data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"{\"path\":\"a."}`,
			`data: {"type":"response.failed","response":{"id":"resp_1","object":"response","status":"failed","error":{"code":"server_error","message":"boom"},"output":[]}}`)
		report := claudeconformance.ValidateStream([]byte(out))
		require.Contains(t, report.Events, "error")
		require.NotContains(t, out, "input_json_delta")
		require.NotContains(t, report.Events, "message_stop")
	})

	t.Run("responses_terminal_snapshot_without_item_done", func(t *testing.T) {
		t.Parallel()
		out := convertClaudeStreamForTest(t,
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"edit","arguments":""}}`,
			`data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"[\"a.go\""}`,
			`data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"]"}`,
			`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"edit","arguments":"[\"a.go\"]"}],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}`)
		msg := requireConformantClaudeStream(t, out)
		require.JSONEq(t, `{"INVALID_JSON":"[\"a.go\"]"}`, msg.ToolUses()[0].Input)
		require.Equal(t, "tool_use", msg.StopReason)
	})
}

// TestClaudeStreamEmitterPingsWhileBufferingToolInput verifies a long tool
// input does not leave the client silent: while fragments are buffered, ping
// events go out once the keep-alive interval elapses, never before
// message_start, and the stream stays conformant.
func TestClaudeStreamEmitterPingsWhileBufferingToolInput(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	em := NewClaudeStreamEmitter(&sb, nil)
	em.keepAlive = time.Nanosecond
	index := em.StartBlock(relaymodel.ClaudeContent{Type: "tool_use", ID: "toolu_1", Name: "edit"})
	em.InputJSONDelta(index, `{"a":`)
	require.NotContains(t, sb.String(), "ping", "no event may precede message_start")

	sb.Reset()
	em = NewClaudeStreamEmitter(&sb, nil)
	em.keepAlive = time.Nanosecond
	em.Start("", "m", relaymodel.ClaudeUsage{InputTokens: 1})
	index = em.StartBlock(relaymodel.ClaudeContent{Type: "tool_use", ID: "toolu_1", Name: "edit"})
	for _, fragment := range []string{`{"a":`, `1,`, `"b":2}`} {
		time.Sleep(time.Millisecond)
		em.InputJSONDelta(index, fragment)
	}
	em.Finish("tool_use", relaymodel.ClaudeUsage{InputTokens: 1, OutputTokens: 3})
	report := claudeconformance.ValidateStream([]byte(sb.String()))
	require.Empty(t, report.Violations, sb.String())
	require.Equal(t, 3, strings.Count(sb.String(), "event: ping\n"))
	require.JSONEq(t, `{"a":1,"b":2}`, report.Message.ToolUses()[0].Input)

	sb.Reset()
	em = NewClaudeStreamEmitter(&sb, nil)
	em.Start("", "m", relaymodel.ClaudeUsage{InputTokens: 1})
	index = em.StartBlock(relaymodel.ClaudeContent{Type: "tool_use", ID: "toolu_1", Name: "edit"})
	em.InputJSONDelta(index, `{"a":1}`)
	require.NotContains(t, sb.String(), "ping", "a recently written stream needs no ping")

	sb.Reset()
	em = NewClaudeStreamEmitter(&sb, nil)
	em.keepAlive = time.Nanosecond
	em.Start("", "m", relaymodel.ClaudeUsage{InputTokens: 1})
	index = em.StartBlock(relaymodel.ClaudeContent{Type: "tool_use", ID: "toolu_1", Name: "edit"})
	em.Fail("", "boom")
	time.Sleep(time.Millisecond)
	em.InputJSONDelta(index, `{"a":1}`)
	require.NotContains(t, sb.String(), "ping", "nothing follows an error event")
}
