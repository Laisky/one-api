package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// TestSummarizeEmbeddingInputShapes verifies admission classifies every
// supported provider shape without fetching media, skips top-level strings
// (already counted as text) and counts unrecognized objects as unclassified.
func TestSummarizeEmbeddingInputShapes(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		media       relaymodel.EmbeddingMediaItems
		text        bool
		tokenIDs    int
	}{
		{name: "strings_only", input: `["a","b"]`},
		{name: "single_string", input: `"a"`},
		{name: "openai_parts", input: `[{"type":"text","text":"cat"},{"type":"image_url","image_url":{"url":"u"}},{"type":"video_url","video_url":{"url":"v"}}]`,
			media: relaymodel.EmbeddingMediaItems{Images: 1, Videos: 1}, text: true},
		{name: "voyage_content", input: `[{"content":[{"type":"text","text":"cat"},{"type":"image_base64","image_base64":"data:"}]}]`,
			media: relaymodel.EmbeddingMediaItems{Images: 1}, text: true},
		{name: "jina_dashscope_keys", input: `[{"image":"u"},{"text":"cat"},{"video":"v"},{"audio":"a"},{"pdf":"p"}]`,
			media: relaymodel.EmbeddingMediaItems{Images: 1, Videos: 1, Audios: 1, Documents: 1}, text: true},
		{name: "gemini_parts", input: `[{"parts":[{"inline_data":{"mime_type":"image/png","data":"x"}},{"file_data":{"file_uri":"f","mime_type":"video/mp4"}},{"inlineData":{"mimeType":"audio/wav"}},{"file_data":{"mime_type":"application/pdf"}}]}]`,
			media: relaymodel.EmbeddingMediaItems{Images: 1, Videos: 1, Audios: 1, Documents: 1}},
		{name: "gemini_part_without_mime", input: `[{"file_data":{"file_uri":"f"}}]`, media: relaymodel.EmbeddingMediaItems{Unknown: 1}},
		{name: "single_object", input: `{"image":"u"}`, media: relaymodel.EmbeddingMediaItems{Images: 1}},
		{name: "unknown_type", input: `[{"type":"hologram","hologram":"h"}]`, media: relaymodel.EmbeddingMediaItems{Unknown: 1}},
		{name: "unknown_keys", input: `[{"role":"user"}]`, media: relaymodel.EmbeddingMediaItems{Unknown: 1}},
		{name: "token_ids", input: `[1,2,3]`, tokenIDs: 3},
		{name: "token_id_batches", input: `[[1,2],[3,4,5]]`, tokenIDs: 5},
		{name: "too_deep", input: `[[[[[[[[[{"image":"u"}]]]]]]]]]`, media: relaymodel.EmbeddingMediaItems{Unknown: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input any
			require.NoError(t, json.Unmarshal([]byte(tc.input), &input))
			summary, err := summarizeEmbeddingInput(input, "text-embedding-3-small", true)
			require.NoError(t, err)
			require.Equal(t, tc.media, summary.media)
			switch {
			case tc.tokenIDs > 0:
				require.Equal(t, tc.tokenIDs, summary.textTokens)
			case tc.text:
				require.Positive(t, summary.textTokens)
			default:
				require.Zero(t, summary.textTokens)
			}
		})
	}
}

// TestSummarizeEmbeddingInputMeasuredSkipsText verifies the provider-measured
// path classifies media without tokenizing nested text, and that a typed
// string slice is text rather than unclassified media.
func TestSummarizeEmbeddingInputMeasuredSkipsText(t *testing.T) {
	var input any
	require.NoError(t, json.Unmarshal([]byte(`[{"parts":[{"text":"cat"},{"inline_data":{"mime_type":"image/png"}}]}]`), &input))
	summary, err := summarizeEmbeddingInput(input, "m", false)
	require.NoError(t, err)
	require.Zero(t, summary.textTokens)
	require.Equal(t, relaymodel.EmbeddingMediaItems{Images: 1}, summary.media)

	summary, err = summarizeEmbeddingInput([]string{"a cat", "a dog"}, "text-embedding-3-small", true)
	require.NoError(t, err)
	require.Positive(t, summary.textTokens)
	require.True(t, summary.media.Empty())
}

// TestSummarizeEmbeddingInputBoundsMediaItems verifies a request carrying more
// non-text items than the admission bound is refused instead of reserved.
func TestSummarizeEmbeddingInputBoundsMediaItems(t *testing.T) {
	items := strings.Repeat(`{"image":"u"},`, quotautil.MaxEmbeddingMediaItems)
	var input any
	require.NoError(t, json.Unmarshal([]byte(`[`+items+`{"image":"u"}]`), &input))
	_, err := summarizeEmbeddingInput(input, "m", true)
	require.Error(t, err)

	require.NoError(t, json.Unmarshal([]byte(`[`+strings.TrimSuffix(items, ",")+`]`), &input))
	summary, err := summarizeEmbeddingInput(input, "m", true)
	require.NoError(t, err)
	require.Equal(t, quotautil.MaxEmbeddingMediaItems, summary.media.Images)
}
