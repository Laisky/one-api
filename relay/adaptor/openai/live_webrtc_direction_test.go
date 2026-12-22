package openai

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLiveSDPSessionDirection checks that a direction of the whole session applies to its
// video section unless that has its own.
func TestLiveSDPSessionDirection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		session, media string
		offer, answer  bool
	}{
		{"inactive", "", false, false}, {"sendonly", "", true, false}, {"recvonly", "", false, true},
		{"inactive", "a=sendrecv\r\n", true, true}, {"sendrecv", "a=inactive\r\n", false, false},
	} {
		sdp := "v=0\r\na=" + tc.session + "\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n" + tc.media
		require.Equal(t, tc.offer, LiveSDPOffersVideo(sdp), sdp)
		require.Equal(t, tc.answer, LiveSDPAcceptsVideo(sdp), sdp)
	}
}
