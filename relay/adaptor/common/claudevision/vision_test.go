package claudevision

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestHighResolutionReservationFollowsTheRelease proves the published rule: the
// high-resolution tier covers Claude 4.7 and later under every spelling the
// platforms use, and nothing else.
func TestHighResolutionReservationFollowsTheRelease(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"claude-opus-4-7":            true,
		"claude-opus-4-8":            true,
		"claude-opus-4-7@20260416":   true,
		"claude-sonnet-5":            true,
		"claude-opus-5":              true,
		"claude-haiku-5-5":           true,
		"claude-fable-5-1":           true,
		"claude-fable-5-2":           true,
		"claude-mythos-5-2-fast":     true,
		"claude-opus-5-5-fast":       true,
		"claude-sonnet-5-5":          true,
		"claude-opus-5-6":            true,
		" Claude-Sonnet-5-6 ":        true,
		"claude-opus-4-6":            false,
		"claude-sonnet-4-6":          false,
		"claude-haiku-4-5@20251001":  false,
		"claude-sonnet-4-20250514":   false,
		"claude-3-5-sonnet-20241022": false,
		"claude-tenant-chat":         false,
		"anthropic/claude-opus-4.7":  false,
		"gpt-5.6":                    false,
		"":                           false,
	} {
		require.Equal(t, want, UsesHighResolutionImageReservation(name), name)
	}
}
