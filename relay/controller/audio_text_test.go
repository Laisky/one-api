package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSubtitleText verifies that the metered text of a transcript is the first line after
// each timestamp of an srt or vtt file, and the whole of a plain text.
func TestSubtitleText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, want string }{
		{name: "srt keeps the first line of a cue", want: "HelloWorld",
			body: "1\r\n00:00:00,000 --> 00:00:01,000\r\nHello\r\nIgnored second line\r\n\r\n2\r\n00:00:01,000 --> 00:00:02,000\r\nWorld\r\n"},
		{name: "last line without a newline", want: "Tail text", body: "1\n00:00:00,000 --> 00:00:01,000\nTail text"},
		{name: "vtt", want: "AlphaBeta", body: "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nAlpha\n\n00:00:01.000 --> 00:00:02.000\nBeta\n"},
		{name: "plain text", want: "First\nSecond", body: "First\nSecond\n"},
	} {
		require.Equal(t, tc.want, subtitleText([]byte(tc.body)), tc.name)
	}
}
