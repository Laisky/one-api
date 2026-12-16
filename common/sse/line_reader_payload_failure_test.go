package sse

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLineReaderDeliversLargeReadFailureBeforeAdvancing ensures a decoding
// caller cannot accidentally turn a one-shot transport error into clean EOF.
func TestLineReaderDeliversLargeReadFailureBeforeAdvancing(t *testing.T) {
	for _, discard := range []bool{false, true} {
		name := "payload_read"
		if discard {
			name = "discard"
		}
		t.Run(name, func(t *testing.T) {
			source := &joinedEOFTerminalReader{prefix: strings.NewReader("data: " + strings.Repeat("x", 513)), terminal: io.ErrUnexpectedEOF}
			reader := NewLineReader(source, 32)
			line, err := reader.Next()
			require.NoError(t, err)
			require.True(t, line.Oversized)
			if !discard {
				_, err = io.ReadAll(line.Large)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			}
			_, err = reader.Next()
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			_, err = reader.Next()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}
