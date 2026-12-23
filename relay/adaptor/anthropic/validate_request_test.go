package anthropic

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestValidateClaudeRequest pins which native requests are refused before their body is
// forwarded.
func TestValidateClaudeRequest(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		content, schema any
		wantErr         string
	}{
		"text":                 {content: "hi"},
		"blocks":               {content: []any{map[string]any{"type": "text", "text": "hi"}}},
		"null content":         {},
		"object content":       {content: map[string]any{"type": "text"}, wantErr: "failed to unmarshal message content"},
		"no schema":            {content: "hi"},
		"schema":               {content: "hi", schema: map[string]any{"type": "object"}},
		"schema not an object": {content: "hi", schema: "text", wantErr: "validation failed: decode tool schema"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := ValidateClaudeRequest(&model.ClaudeRequest{
				Messages: []model.ClaudeMessage{{Role: "user", Content: tc.content}},
				Tools:    []model.ClaudeTool{{Name: "lookup", InputSchema: tc.schema}},
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
