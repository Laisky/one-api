package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireClaudePromptTokens returns a checked native quote for valid test inputs
// and fails the test if source decoding or arithmetic validation rejects it.
func requireClaudePromptTokens(t testing.TB, ctx context.Context, request *ClaudeMessagesRequest) int {
	t.Helper()
	tokens, err := getClaudeMessagesPromptTokens(ctx, request)
	require.NoError(t, err)
	return tokens
}

// requireClaudeDocumentTokens returns a checked document-only estimate for valid
// traversal fixtures and fails the test on an unexpected validation error.
func requireClaudeDocumentTokens(t testing.TB, request *ClaudeMessagesRequest) int {
	t.Helper()
	tokens, err := countClaudeNativeDocumentAllowance(context.Background(), request)
	require.NoError(t, err)
	return tokens
}
