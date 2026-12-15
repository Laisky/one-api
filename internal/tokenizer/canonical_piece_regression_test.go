//go:build !race

package tiktoken

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// The race-instrumented standard regexp allocates even with FindString.
func TestCanonicalPiecePrefixDoesNotAllocateAnIndex(t *testing.T) {
	matcher := regexp.MustCompile(`^[a-z]+`)
	require.Equal(t, 5, canonicalPieceLength("hello next", matcher))
	allocations := testing.AllocsPerRun(100, func() {
		_ = canonicalPieceLength("hello next", matcher)
	})
	require.Zero(t, allocations, "the prefix length should not require a match index slice")
}
