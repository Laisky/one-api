package openai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGeneratesTokensSkipsOnlyNonGeneratingModes pins which relay modes get a
// completion limit: embeddings, moderation and rerank requests generate no
// tokens, while every generating mode keeps the DEFAULT_MAX_TOKEN behaviour.
// Parameters: t runs the cases. Returns: none.
func TestGeneratesTokensSkipsOnlyNonGeneratingModes(t *testing.T) {
	for _, mode := range []int{relaymode.Embeddings, relaymode.Moderations, relaymode.Rerank} {
		require.False(t, generatesTokens(mode), relaymode.String(mode))
	}
	for _, mode := range []int{relaymode.Unknown, relaymode.ChatCompletions, relaymode.Completions,
		relaymode.ResponseAPI, relaymode.ClaudeMessages} {
		require.True(t, generatesTokens(mode), relaymode.String(mode))
	}
}
