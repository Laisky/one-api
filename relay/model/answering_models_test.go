package model

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSameModelName proves which spellings of a name in a provider's answer stand for the
// requested model, whose price they must not change.
func TestSameModelName(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		same        bool
	}{
		{"gpt-4o", "gpt-4o", true},
		{"gpt-4o", "gpt-4o-2024-08-06", true},
		{"gpt-4o", "gpt-4o-mini-2024-07-18", false},
		{"gpt-4o-2024-05-13", "gpt-4o-2024-08-06", false},
		{"gpt-4", "gpt-4-0613", true},
		{"gpt-4", "gpt-4-32k-0613", false},
		{"gpt-4", "gpt-4-1106-preview", false},
		{"openai/gpt-4o", "GPT-4o", true},
		{"openrouter/openai/gpt-4o", "gpt-4o-2024-08-06", true},
		{"claude-haiku-4-5", "claude-haiku-4-5-20251001", true},
		{"claude-haiku-4.5", "anthropic/claude-haiku-4-5-20251001", true},
		{"claude-haiku-4-5@20251001", "claude-haiku-4-5-20251001", true},
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", "claude-sonnet-4-5-20250929", true},
		{"claude-sonnet-4-5", "claude-sonnet-4", false},
		{"mistral-medium-latest", "mistral-medium", true},
		{"mistral-medium-latest", "mistral-medium-2505", true},
		{"mistral-medium-2505", "mistral-medium-2508", false},
		{"meta-llama/llama-3.3-70b-instruct:free", "meta-llama/llama-3.3-70b-instruct", true},
		{"meta-llama/llama-3.3-70b-instruct:free", "meta-llama/llama-3.3-70b-instruct:nitro", false},
		{"doubao-seed-2-1-pro", "doubao-seed-2-1-pro-260915", true},
		{"doubao-seed-2-1-pro-260628", "doubao-seed-2-1-pro-260915", false},
		{"doubao-seed-2-1-pro", "doubao-seed-2-1-lite-260915", false},
		{"deepseek-v4-1-flash", "deepseek-v4-1-flash-economy-261214", false},
		{"deepseek-chat", "deepseek-reasoner", false},
		{"gemini-2.5-pro", "models/gemini-2.5-pro-preview-05-06", false},
		{"gemini-2.5-pro-preview", "gemini-2.5-pro-preview-05-06", true},
		{"ft:gpt-4o-mini-2024-07-18:org::abc", "ft:gpt-4o-mini-2024-07-18:org::abc", true},
		{"ft:gpt-4o-mini-2024-07-18:org::abc", "gpt-4o-mini-2024-07-18", false},
		{"gpt-4o", "", false},
		{"", "", true},
	} {
		require.Equal(t, tc.same, SameModelName(tc.left, tc.right), "%q and %q", tc.left, tc.right)
		require.Equal(t, tc.same, SameModelName(tc.right, tc.left), "%q and %q", tc.right, tc.left)
	}
}

// TestAnswerReaderModels proves that the names of the answering models are found in every
// answer format, whatever pieces it arrives in, that content which looks like such a name
// is not one, and that names, their length and their number are bounded.
func TestAnswerReaderModels(t *testing.T) {
	long := strings.Repeat("x", maxAnsweredModelName+1)
	for name, tc := range map[string]struct {
		answer string
		want   []string
	}{
		"chat":          {`{"id":"1","choices":[{"message":{"content":"{\"model\":\"fake\"}","tool_calls":[{"function":{"arguments":"{}"},"model":"nested"}]}}],"model":"gpt-4o"}`, []string{"gpt-4o"}},
		"claude":        {`{"content":[{"type":"text","text":"x","model":"nested"}],"model":"claude"}`, []string{"claude"}},
		"gemini":        {`{"candidates":[],"modelVersion":"gemini-3-pro"}`, []string{"gemini-3-pro"}},
		"cut_document":  {`{"model":"gpt-4o","choices":[{"message":{"content":"cut`, []string{"gpt-4o"}},
		"chat_stream":   {"data: {\"model\":\"\",\"choices\":[]}\n\ndata: {\"model\":\"a\",\"choices\":[]}\n\ndata: {\"model\":\"a\",\"choices\":[]}\n\ndata: {\"model\": \"b\",\"choices\":[]}\n\ndata: [DONE]\n\n", []string{"a", "b"}},
		"claude_stream": {"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"1\",\"model\":\"claude\"}}\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\n", []string{"claude"}},
		"responses":     {"data: {\"type\":\"response.created\",\"response\":{\"id\":\"1\",\"model\":\"gpt\"}}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"\\\"model\\\":\\\"fake\\\"\"}\n\n", []string{"gpt"}},
		"cut_stream":    {"data: {\"model\":\"a\",\"choices\":[]}\n\ndata: {\"model\":\"b\",\"choi", []string{"a", "b"}},
		"no_name":       {`{"choices":[]}`, nil},
		"not_a_name":    {`{"model":{"name":"x"}}`, nil},
		"too_long":      {`{"model":"` + long + `"}`, nil},
		"empty":         {"", nil},
	} {
		for _, size := range []int{1, 7, 1 << 20} {
			for _, declared := range []bool{false, true} {
				if declared && !strings.HasPrefix(tc.answer, "data:") && !strings.HasPrefix(tc.answer, "event:") {
					continue
				}
				reader := AnswerReader{EventStream: declared}
				for rest := []byte(tc.answer); len(rest) > 0; rest = rest[min(size, len(rest)):] {
					reader.Observe(rest[:min(size, len(rest))])
				}
				models, _ := reader.Finish()
				require.Equal(t, tc.want, models, "%s in pieces of %d", name, size)
			}
		}
	}
	var many AnswerReader
	for index := range 2 * maxAnsweredModels {
		many.Observe(fmt.Appendf(nil, "data: {\"model\":\"m%d\"}\n", index))
	}
	models, _ := many.Finish()
	require.Len(t, models, maxAnsweredModels)
}
