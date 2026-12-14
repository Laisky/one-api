package controller

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

func TestTraceDurationsSeparateBodyAndRelay(t *testing.T) {
	received, sent, headers, bufferedBody, firstWrite, streamedBody, finished := int64(100), int64(110), int64(140), int64(200), int64(240), int64(300), int64(320)
	stamps := &model.TraceTimestamps{
		RequestReceived: &received, RequestForwarded: &sent, FirstUpstreamResponse: &headers,
		FirstClientResponse: &firstWrite, RequestCompleted: &finished,
	}
	t.Run("legacy or interrupted response", func(t *testing.T) {
		durations := calculateTraceDurations(stamps)
		require.Equal(t, int64(100), durations["response_processing_time"])
		require.NotContains(t, durations, "upstream_body_time")
		require.NotContains(t, durations, "relay_after_upstream_time")
		require.NotContains(t, durations, "streaming_time")
	})
	t.Run("buffered response", func(t *testing.T) {
		buffered := *stamps
		buffered.UpstreamCompleted = &bufferedBody
		durations := calculateTraceDurations(&buffered)
		require.Equal(t, int64(30), durations["upstream_response_time"])
		require.Equal(t, int64(60), durations["upstream_body_time"])
		require.Equal(t, int64(40), durations["relay_after_upstream_time"])
		require.Equal(t, int64(100), durations["response_processing_time"])
		require.Equal(t, int64(220), durations["total_time"])
		require.NotContains(t, durations, "streaming_time")
	})
	t.Run("streaming response", func(t *testing.T) {
		streamed := *stamps
		streamed.UpstreamCompleted = &streamedBody
		durations := calculateTraceDurations(&streamed)
		require.Equal(t, int64(160), durations["upstream_body_time"])
		require.Equal(t, int64(60), durations["streaming_time"])
		require.NotContains(t, durations, "relay_after_upstream_time")
	})
}
