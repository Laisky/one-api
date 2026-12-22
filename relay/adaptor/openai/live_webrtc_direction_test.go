package openai

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestLiveSDPSessionDirection(t *testing.T) {
	for _, tc := range []struct {
		dir, override string
		offer, answer bool
	}{
		{"inactive", "", false, false}, {"sendonly", "", true, false}, {"recvonly", "", false, true},
		{"inactive", "a=sendrecv\r\n", true, true}, {"sendrecv", "a=inactive\r\n", false, false},
	} {
		sdp := "v=0\r\na=" + tc.dir + "\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n" + tc.override
		require.Equal(t, tc.offer, LiveSDPOffersVideo(sdp), sdp)
		require.Equal(t, tc.answer, LiveSDPAcceptsVideo(sdp), sdp)
	}
}
