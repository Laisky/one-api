package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestClaudeVersionAtLeast covers both naming schemes, release dates and names
// without a version.
func TestClaudeVersionAtLeast(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]struct {
		major, minor int
		known        bool
	}{
		"claude-opus-4-8":               {4, 8, true},
		"claude-sonnet-5":               {5, 0, true},
		"Claude-Opus-5-6":               {5, 6, true},
		"claude-opus-5-5-fast":          {5, 5, true},
		"claude-haiku-4-5@20251001":     {4, 5, true},
		"claude-sonnet-4-20250514":      {4, 0, true},
		"claude-3-5-sonnet-v2@20241022": {3, 5, true},
		"claude-3-haiku-20240307":       {3, 0, true},
		"claude-instant-1.2":            {1, 2, true},
		"claude-mythos-preview":         {0, 0, false},
		"gemini-2.5-pro":                {0, 0, false},
	} {
		major, minor, known := claudeVersion(name)
		require.Equal(t, want.known, known, name)
		require.Equal(t, [2]int{want.major, want.minor}, [2]int{major, minor}, name)
	}
	require.True(t, ClaudeVersionAtLeast("claude-opus-4-5", 4, 5))
	require.True(t, ClaudeVersionAtLeast("claude-sonnet-5", 4, 7))
	require.False(t, ClaudeVersionAtLeast("claude-sonnet-4-6", 4, 7))
	require.False(t, ClaudeVersionAtLeast("claude-mythos-preview", 1, 0))
}
