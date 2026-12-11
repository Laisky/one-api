//go:build azurespeech_live

package azure

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestAzureSpeechLive tests two very short synthetic WAV requests only when
// explicitly enabled and provisioned with a non-production Speech key.
// Response bodies and credentials never appear in test logs.
func TestAzureSpeechLive(t *testing.T) {
	if os.Getenv("ONE_API_AZURE_SPEECH_LIVE") != "1" {
		t.Skip("Azure Speech live smoke is opt-in")
	}
	key := os.Getenv("ONE_API_AZURE_SPEECH_TEST_KEY")
	require.NotEmpty(t, key, "non-production Speech resource key is required")
	endpoint, err := SpeechEndpoint(os.Getenv("ONE_API_AZURE_SPEECH_TEST_ENDPOINT"))
	require.NoError(t, err)
	u, err := url.Parse(endpoint)
	require.NoError(t, err)
	host := strings.ToLower(u.Hostname())
	require.True(t, strings.HasSuffix(host, ".tts.speech.microsoft.com") || strings.HasSuffix(host, ".cognitiveservices.azure.com"), "expected a Microsoft Speech endpoint")
	hc := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	for _, model := range []string{SpeechOpenAIVoices, SpeechOpenAIHDVoices} {
		t.Run(model, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"model": model, "input": "Microphone test.", "voice": "alloy", "response_format": "wav"})
			require.NoError(t, err)
			speech, err := PrepareSpeech(body, model)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, bytes.NewReader(speech.SSML))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/ssml+xml")
			req.Header.Set("User-Agent", "One API Speech Smoke")
			req.Header.Set("Ocp-Apim-Subscription-Key", key)
			req.Header.Set("X-Microsoft-OutputFormat", speech.OutputFormat)
			resp, err := hc.Do(req)
			require.NoError(t, err)
			defer func() { require.NoError(t, resp.Body.Close()) }()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var prefix [12]byte
			_, err = io.ReadFull(resp.Body, prefix[:])
			require.NoError(t, err)
			require.Equal(t, "RIFF", string(prefix[:4]))
			require.Equal(t, "WAVE", string(prefix[8:]))
		})
	}
}
