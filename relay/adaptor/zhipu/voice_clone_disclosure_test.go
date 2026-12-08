package zhipu

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDoVoiceCloneResponseNeverEchoesRawBody requires a failed voice-clone
// response without Zhipu's error envelope to be described generically rather
// than echoed to the client or into diagnostics.
func TestDoVoiceCloneResponseNeverEchoesRawBody(t *testing.T) {
	t.Parallel()
	const secret = "internal-host-10.0.0.7"
	resp := &http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     http.Header{"Content-Type": []string{"text/html"}},
		Body:       io.NopCloser(strings.NewReader("<html>" + secret + "</html>")),
	}
	c, _ := newVoiceCloneTestContext()
	usage, bizErr := (&Adaptor{}).DoVoiceCloneResponse(c, resp, nil)
	require.Nil(t, usage)
	require.NotNil(t, bizErr)
	require.Equal(t, http.StatusBadGateway, bizErr.StatusCode)
	require.Equal(t, "upstream returned HTTP 502 with an unrecognized error body (content-type text/html, 35 bytes)", bizErr.Message)
	require.NotContains(t, bizErr.RawError.Error(), secret)
}
