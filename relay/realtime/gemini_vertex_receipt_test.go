package realtime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// vertexLiveTurnReceipt was captured on 2026-12-22 from a gemini-3.8-live
// session on Vertex AI. Vertex names the response counters candidates*, where
// the Gemini Developer API names them response*.
const vertexLiveTurnReceipt = `{"promptTokenCount":8,"candidatesTokenCount":28,"totalTokenCount":72,"promptTokensDetails":[{"modality":"TEXT","tokenCount":8}],"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":2},{"modality":"AUDIO","tokenCount":26}],"thoughtsTokenCount":36}`

// TestGeminiLiveVertexReceiptBills replays a captured Vertex turn. Parameters: t
// is the test handle. Returns: none. The receipt must settle exactly: rejecting
// it ended every Vertex session after its first turn at the reserved estimate.
func TestGeminiLiveVertexReceiptBills(t *testing.T) {
	t.Parallel()
	record, err := DecodeGeminiUsage([]byte(vertexLiveTurnReceipt))
	require.NoError(t, err)
	require.Equal(t, Tokens{Input: 8, Text: 8, Output: 64, OutputText: 38, OutputAudio: 26, ReasoningTokens: 36}, record.Tokens)

	collector := NewGeminiLedger()
	for _, frame := range []string{
		`{"serverContent":{}}`,
		`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AAAA"}}]},"outputTranscription":{"text":"Ready."}}}`,
		`{"serverContent":{"generationComplete":true}}`,
		`{"serverContent":{"turnComplete":true},"usageMetadata":` + vertexLiveTurnReceipt + `}`,
	} {
		require.NoError(t, collector.Observe([]byte(frame)))
	}
	ledger := collector.Finish(false)
	require.False(t, ledger.HasUsageGap())
	require.Equal(t, int64(8), ledger.InputTokens)
	require.Equal(t, int64(64), ledger.OutputTokens)
}

// TestGeminiLiveResponseCounterNames covers a receipt that carries both spellings
// of the response counters. Parameters: t is the test handle. Returns: none.
// Equal values are one count, never two; contradicting values are rejected, so
// the session settles at its estimate instead of at the smaller number.
func TestGeminiLiveResponseCounterNames(t *testing.T) {
	t.Parallel()
	const text = `[{"modality":"TEXT","tokenCount":20}]`
	for _, tc := range []struct {
		name, raw string
		ok        bool
	}{
		{"vertex_only", `{"promptTokenCount":5,"candidatesTokenCount":20,"totalTokenCount":25,"candidatesTokensDetails":` + text + `}`, true},
		{"both_equal", `{"promptTokenCount":5,"responseTokenCount":20,"candidatesTokenCount":20,"totalTokenCount":25,"responseTokensDetails":` + text + `,"candidatesTokensDetails":` + text + `}`, true},
		{"mixed_names", `{"promptTokenCount":5,"responseTokenCount":20,"totalTokenCount":25,"candidatesTokensDetails":` + text + `}`, true},
		{"different_counts", `{"promptTokenCount":5,"responseTokenCount":20,"candidatesTokenCount":30,"totalTokenCount":25}`, false},
		{"different_details", `{"promptTokenCount":5,"responseTokenCount":20,"totalTokenCount":25,"responseTokensDetails":` + text + `,"candidatesTokensDetails":[{"modality":"AUDIO","tokenCount":20}]}`, false},
		{"negative", `{"promptTokenCount":5,"candidatesTokenCount":-1,"totalTokenCount":4}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record, err := DecodeGeminiUsage([]byte(tc.raw))
			if !tc.ok {
				require.ErrorIs(t, err, ErrInvalidUsage)
				return
			}
			require.NoError(t, err)
			require.Equal(t, Tokens{Input: 5, Unallocated: 5, Output: 20, OutputText: 20}, record.Tokens)
		})
	}
}
