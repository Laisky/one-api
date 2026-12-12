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

// TestAzureUnifiedResourceLive qualifies one Foundry AIServices resource as one
// Azure channel: an Azure OpenAI chat request and an Azure Speech synthesis
// request, both with the same resource key, only when explicitly enabled.
// Response bodies and credentials never appear in test logs.
func TestAzureUnifiedResourceLive(t *testing.T) {
	if os.Getenv("ONE_API_AZURE_UNIFIED_LIVE") != "1" {
		t.Skip("Azure unified resource qualification is opt-in")
	}
	key := os.Getenv("ONE_API_AZURE_UNIFIED_TEST_KEY")
	require.NotEmpty(t, key, "non-production AIServices resource key is required")
	base := strings.TrimRight(os.Getenv("ONE_API_AZURE_UNIFIED_TEST_BASE_URL"), "/")
	require.NotEmpty(t, base, "the resource's Azure OpenAI base URL is required")
	deployment := os.Getenv("ONE_API_AZURE_UNIFIED_TEST_CHAT_DEPLOYMENT")
	require.NotEmpty(t, deployment, "a chat deployment name is required")
	apiVersion := os.Getenv("ONE_API_AZURE_UNIFIED_TEST_API_VERSION")
	if apiVersion == "" {
		apiVersion = "2024-10-21"
	}
	speechEndpoint, err := SpeechEndpoint(os.Getenv("ONE_API_AZURE_UNIFIED_TEST_SPEECH_ENDPOINT"))
	require.NoError(t, err)
	hc := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}

	t.Run("azure_openai_chat", func(t *testing.T) {
		chatURL := base + "/openai/deployments/" + url.PathEscape(deployment) + "/chat/completions?api-version=" + url.QueryEscape(apiVersion)
		body, err := json.Marshal(map[string]any{
			"messages":   []map[string]string{{"role": "user", "content": "Reply with the word ok."}},
			"max_tokens": 5,
		})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, chatURL, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("api-key", key)
		resp, err := hc.Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var parsed struct {
			Choices []json.RawMessage `json:"choices"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&parsed))
		require.NotEmpty(t, parsed.Choices)
	})

	t.Run("azure_speech_synthesis", func(t *testing.T) {
		body, err := json.Marshal(map[string]string{"model": SpeechOpenAIVoices, "input": "Microphone test.", "voice": "alloy", "response_format": "wav"})
		require.NoError(t, err)
		speech, err := PrepareSpeech(body, SpeechOpenAIVoices)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, speechEndpoint, bytes.NewReader(speech.SSML))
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
