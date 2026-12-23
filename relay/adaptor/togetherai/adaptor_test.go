package togetherai_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/togetherai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// TestGetRequestURL verifies that a TogetherAI channel sends Claude Messages to chat
// completions and keeps the documented OpenAI-compatible paths.
func TestGetRequestURL(t *testing.T) {
	t.Parallel()
	for requestPath, want := range map[string]string{
		"/v1/messages":           "/v1/chat/completions",
		"/v1/images/generations": "/v1/images/generations",
		"/v1/audio/speech":       "/v1/audio/speech",
		"/v1/completions":        "/v1/completions",
	} {
		url, err := (&openai.Adaptor{}).GetRequestURL(&meta.Meta{
			ChannelType:    channeltype.TogetherAI,
			BaseURL:        "https://api.together.xyz",
			RequestURLPath: requestPath,
		})
		require.NoError(t, err, requestPath)
		require.Equal(t, "https://api.together.xyz"+want, url)
	}
}

// TestModelListIncludesCurrentCatalog verifies that TogetherAI lists its current public
// models, also those without published pricing metadata.
func TestModelListIncludesCurrentCatalog(t *testing.T) {
	t.Parallel()
	require.Contains(t, togetherai.ModelList, "openai/gpt-oss-20b")
	require.Contains(t, togetherai.ModelList, "google/flash-image-3.1")
	require.Contains(t, togetherai.ModelList, "openai/whisper-large-v3")
	require.Contains(t, togetherai.ModelList, "intfloat/multilingual-e5-large-instruct")
	require.NotEmpty(t, togetherai.ModelRatios["google/imagen-4.0-fast"].Image)
	require.NotEmpty(t, togetherai.ModelRatios["openai/whisper-large-v3"].Audio)
}
