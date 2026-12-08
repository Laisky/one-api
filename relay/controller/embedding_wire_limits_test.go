package controller

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// openAIEmbeddingAnswer answers only the OpenAI embeddings endpoint with a
// one-vector list and a text receipt, and 404s anything else, so a request
// routed elsewhere cannot pass. Parameters: method, path and body describe the
// upstream request. Returns: the fake provider's reply.
func openAIEmbeddingAnswer(method, path string, _ []byte) providerEmbeddingAnswer {
	if method != http.MethodPost || path != "/v1/embeddings" {
		return providerEmbeddingAnswer{Status: http.StatusNotFound, Body: `{"error":{"message":"no such route"}}`}
	}
	return providerEmbeddingAnswer{Status: http.StatusOK, Body: `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],` +
		`"model":"text-embedding-3-small","usage":{"prompt_tokens":3,"total_tokens":3}}`}
}

// TestEmbeddingRequestsCarryNoGenerationLimit drives embeddings requests
// through the real relay to OpenAI and OpenAI-compatible channels and checks
// the provider body. An embeddings request generates no tokens, so the
// gateway must not inject the DEFAULT_MAX_TOKEN completion limit (or rename a
// client max_tokens into one): providers that validate embedding parameters
// strictly reject an unknown max_completion_tokens. The client's own fields
// are forwarded as sent. Parameters: t runs the cases. Returns: none.
func TestEmbeddingRequestsCarryNoGenerationLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		channel int
		body    string
		want    map[string]any
	}{
		{name: "openai_plain", channel: channeltype.OpenAI,
			body: `{"model":"text-embedding-3-small","input":"hello"}`,
			want: map[string]any{"model": "text-embedding-3-small", "input": "hello"}},
		{name: "compatible_with_dimensions", channel: channeltype.OpenAICompatible,
			body: `{"model":"text-embedding-3-small","input":["a","b"],"dimensions":256,"encoding_format":"float"}`,
			want: map[string]any{"model": "text-embedding-3-small", "input": []any{"a", "b"}, "dimensions": float64(256), "encoding_format": "float"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runProviderEmbeddingRelay(t, tc.channel, "text-embedding-3-small", tc.body, 10_000_000, nil, openAIEmbeddingAnswer)
			require.Nil(t, run.apiErr)
			require.Equal(t, http.StatusOK, run.recorder.Code, run.recorder.Body.String())
			require.Len(t, run.calls, 1)
			wire := decodeJSONObject(t, run.calls[0].Body)
			require.NotContains(t, wire, "max_completion_tokens", "an embeddings request carries no generation limit")
			require.NotContains(t, wire, "max_tokens")
			for key, value := range tc.want {
				require.Equal(t, value, wire[key], key)
			}
		})
	}
}
