package controller

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestClaudeFileImageAdmissionCoversTheDocumentedMaximum proves an image the
// gateway cannot measure reserves the most its model may bill for it, at the top
// level and inside a tool result.
func TestClaudeFileImageAdmissionCoversTheDocumentedMaximum(t *testing.T) {
	const highResolution, standard = 4784, 1568
	for name, want := range map[string]int{
		"claude-opus-4-7":           highResolution,
		"claude-opus-4-8":           highResolution,
		"claude-sonnet-5":           highResolution,
		"claude-opus-5":             highResolution,
		"claude-haiku-5-5":          highResolution,
		"claude-fable-5-1":          highResolution,
		"claude-opus-5-5-fast":      highResolution,
		"claude-sonnet-4-6":         standard,
		"claude-haiku-4-5-20251001": standard,
	} {
		for _, blocks := range []string{
			`[{"type":"image","source":{"type":"file","file_id":"test-image"}}]`,
			`[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"file","file_id":"test-image"}}]}]`,
		} {
			var request, plain ClaudeMessagesRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"`+name+`","messages":[{"role":"user","content":`+blocks+`}],"max_tokens":64}`), &request))
			require.NoError(t, json.Unmarshal([]byte(`{"model":"`+name+`","messages":[{"role":"user","content":[]}],"max_tokens":64}`), &plain))
			require.Equal(t, want, requireClaudePromptTokens(t, context.Background(), &request)-requireClaudePromptTokens(t, context.Background(), &plain), "%s %s", name, blocks)
		}
	}
}
