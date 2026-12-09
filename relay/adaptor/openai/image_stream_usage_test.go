package openai

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestImageStreamSumsWhatEachReceiptProves covers final-image receipts that
// each omit a different counter. Every receipt below proves 50 input tokens,
// one through input_tokens and the other only through total_tokens minus
// output_tokens, so the summed usage must carry 100 input tokens and a total
// of 3,612. Summing the raw counters instead would keep only the 50 stated
// input tokens, and a total (1,806) below the summed output, so settlement
// could infer no more than 50 input tokens and under-bill a complete stream.
// Parameters: t runs the case. Returns: none.
func TestImageStreamSumsWhatEachReceiptProves(t *testing.T) {
	const eventType = "image_generation.completed"
	body := imageStreamCompleted(eventType, "AQID", `{"input_tokens":50,"output_tokens":1756,"input_tokens_details":{"text_tokens":50,"image_tokens":0}}`) +
		imageStreamCompleted(eventType, "AQID", `{"output_tokens":1756,"total_tokens":1806}`)
	_, apiErr, usage, receipt := runImageStream(t, io.NopCloser(strings.NewReader(body)), nil)
	require.Nil(t, apiErr)
	require.Equal(t, 2, receipt.Receipts, "both receipts price an image")
	require.False(t, receipt.Interrupted)
	require.NotNil(t, usage)
	require.Equal(t, 100, usage.PromptTokens, "each receipt's provable input is kept")
	require.Equal(t, 3512, usage.CompletionTokens)
	require.Equal(t, 3612, usage.TotalTokens, "the total covers every counted token")
	require.NotNil(t, usage.PromptTokensDetails)
	require.Equal(t, 50, usage.PromptTokensDetails.TextTokens, "only stated modality tokens are classified")
}
