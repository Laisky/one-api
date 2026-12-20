package gemini

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/common/claudeconformance"
	"github.com/Laisky/one-api/relay/meta"
)

// geminiClaudeToolTurn is a Gemini function-call turn: Gemini reports STOP and
// a no-argument call carries no args at all.
const geminiClaudeToolTurn = `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"Paris"}}},{"functionCall":{"name":"list_files"}}]},"finishReason":"STOP","index":0}],` +
	`"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}`

// TestClaudeConformanceGeminiToolTurn verifies both Gemini Claude renderings of
// a function-call turn report stop_reason tool_use, give the argument-less
// call an object input, and satisfy the Messages wire contract.
func TestClaudeConformanceGeminiToolTurn(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
			t.Parallel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
			info := &meta.Meta{ActualModelName: "gemini-2.5-flash", PromptTokens: 5}
			var report claudeconformance.Report
			if stream {
				converted, failure := (&Adaptor{}).convertStreamingToClaudeResponse(c, resp, []byte("data: "+geminiClaudeToolTurn+"\r\n\r\n"), info)
				require.Nil(t, failure)
				body, err := io.ReadAll(converted.Body)
				require.NoError(t, err)
				report = claudeconformance.ValidateStream(body)
			} else {
				converted, failure := (&Adaptor{}).convertNonStreamingToClaudeResponse(c, resp, []byte(geminiClaudeToolTurn), info)
				require.Nil(t, failure)
				body, err := io.ReadAll(converted.Body)
				require.NoError(t, err)
				report = claudeconformance.ValidateMessage(body)
			}
			require.Empty(t, report.Violations)
			require.Equal(t, "tool_use", report.Message.StopReason)
			tools := report.Message.ToolUses()
			require.Len(t, tools, 2)
			require.JSONEq(t, `{"city":"Paris"}`, tools[0].Input)
			require.JSONEq(t, `{}`, tools[1].Input)
			require.NotEqual(t, tools[0].ID, tools[1].ID)
		})
	}
}

// TestClaudeGeminiOddToolArgsSameOnBothPaths sends Gemini function calls whose
// args are not a JSON object and requires the buffered and streamed Claude
// renderings to give the client the same object input: a stringified object is
// unwrapped and anything else keeps its text under INVALID_JSON.
func TestClaudeGeminiOddToolArgsSameOnBothPaths(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		args string
		want string
	}{
		"array":                {args: `[1,2]`, want: `{"INVALID_JSON":"[1,2]"}`},
		"scalar":               {args: `42`, want: `{"INVALID_JSON":"42"}`},
		"plain_string":         {args: `"a.go"`, want: `{"INVALID_JSON":"a.go"}`},
		"stringified_object":   {args: `"{\"city\":\"Paris\"}"`, want: `{"city":"Paris"}`},
		"explicit_null":        {args: `null`, want: `{}`},
		"object_stays_present": {args: `{"city":"Paris"}`, want: `{"city":"Paris"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			turn := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":` + tc.args + `}}]},"finishReason":"STOP","index":0}],` +
				`"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}`
			info := &meta.Meta{ActualModelName: "gemini-2.5-flash", PromptTokens: 5}
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			converted, failure := (&Adaptor{}).convertStreamingToClaudeResponse(c, resp, []byte("data: "+turn+"\r\n\r\n"), info)
			require.Nil(t, failure)
			body, err := io.ReadAll(converted.Body)
			require.NoError(t, err)
			streamed := claudeconformance.ValidateStream(body)
			require.Empty(t, streamed.Violations, string(body))

			c, _ = gin.CreateTestContext(httptest.NewRecorder())
			converted, failure = (&Adaptor{}).convertNonStreamingToClaudeResponse(c, resp, []byte(turn), info)
			require.Nil(t, failure)
			body, err = io.ReadAll(converted.Body)
			require.NoError(t, err)
			buffered := claudeconformance.ValidateMessage(body)
			require.Empty(t, buffered.Violations, string(body))

			require.JSONEq(t, tc.want, buffered.Message.ToolUses()[0].Input)
			require.JSONEq(t, tc.want, streamed.Message.ToolUses()[0].Input)
		})
	}
}

// TestMapGeminiFinishReasonToClaude pins the finishReason mapping: safety
// blocks are refusals rather than stop_sequence (no sequence matched).
func TestMapGeminiFinishReasonToClaude(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]string{
		"STOP": "end_turn", "": "end_turn", "MAX_TOKENS": "max_tokens",
		"CONTINUATION": "max_tokens",
		"SAFETY":       "refusal", "RECITATION": "refusal", "PROHIBITED_CONTENT": "refusal",
		"MALFORMED_FUNCTION_CALL": "end_turn",
	} {
		require.Equal(t, want, mapGeminiFinishReason(reason), reason)
	}
}
