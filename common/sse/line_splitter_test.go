package sse

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLineSplitter proves that a stream has the same lines whatever pieces it arrives in,
// that a line longer than the limit is skipped alone, and that no more than the limit is kept.
func TestLineSplitter(t *testing.T) {
	t.Parallel()
	const limit = 8
	body := "one\n\ntwo\r\n" + strings.Repeat("x", 3*limit) + "\nexactly8\nnine ch 9\nafter\nlast"
	want := []string{"one", "", "two\r", "exactly8", "after", "last"}
	for size := 1; size <= len(body); size++ {
		splitter := LineSplitter{Limit: limit}
		var lines []string
		keep := func(line []byte) { lines = append(lines, string(line)) }
		for piece := range slices.Chunk([]byte(body), size) {
			splitter.Each(piece, keep)
			require.LessOrEqual(t, len(splitter.line), limit)
		}
		splitter.Finish(keep)
		require.Equal(t, want, lines, "pieces of %d", size)
		splitter.Finish(keep)
		require.Len(t, lines, len(want), "a finished splitter holds nothing")
	}
}
