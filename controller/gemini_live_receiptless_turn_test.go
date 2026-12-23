package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGeminiLiveReceiptlessTurnKeepsItsEvidence checks a turn the provider
// ends without usageMetadata before the next turn's receipt. That receipt
// prices only its own generation, so the ended turn's context, input and
// streamed audio must stay in the settlement as an estimate instead of being
// erased. A session whose single turn carries its receipt is the control.
func TestGeminiLiveReceiptlessTurnKeepsItsEvidence(t *testing.T) {
	const (
		measured   = 30_000
		control    = "receipted turn"
		ended      = `{"serverContent":{"turnComplete":true}}`
		transcript = `{"serverContent":{"outputTranscription":{"text":"next"}}}`
		combined   = `{"serverContent":{"modelTurn":{"parts":[{"text":"next"}]},"turnComplete":true},"usageMetadata":{"promptTokenCount":8000,"responseTokenCount":12000,"totalTokenCount":20000,"promptTokensDetails":[{"modality":"TEXT","tokenCount":8000}],"responseTokensDetails":[{"modality":"TEXT","tokenCount":12000}]}}`
	)
	first, next, receipt := liveAudioOutputFrame(4), liveAudioOutputFrame(1), liveReceiptFrame(8000, 0, 0, 12000, 0, 0)
	charges := map[string]int{}
	for name, script := range map[string][]string{
		control:                  {first, receipt},
		"no receipt":             {first, ended, next, receipt},
		"transcription":          {first, ended, transcript, next, receipt},
		"three transcriptions":   {first, ended, transcript, transcript, transcript, next, receipt},
		"next turn in one frame": {first, ended, combined},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLiveBudgetEnv(t, liveBudgetOptions{Balance: 1_000_000, Script: map[int][]string{1: script}, Final: 1}, nil)
			conn := env.connect("")
			sendLive(t, conn, liveTextFrame(600))
			_ = awaitClose(conn, 3*time.Second)
			row := env.settled()
			charges[name] = row.Quota
			if name == control {
				require.EqualValues(t, measured, row.Quota)
				require.Equal(t, true, row.Metadata["realtime_billing_complete"])
				require.Nil(t, row.Metadata[model.LogMetadataKeyEstimatedCharge])
				return
			}
			require.EqualValues(t, measured, row.Metadata["realtime_observed_quota"], "the receipt stays authoritative for its own turn")
			require.Greater(t, row.Quota, measured, "the receipt-less turn's incurred work is still charged")
			require.LessOrEqual(t, float64(row.Quota), row.Metadata["realtime_budget_reserved"].(float64), "estimates never exceed the prepaid reservation")
			require.Equal(t, false, row.Metadata["realtime_billing_complete"])
			require.Equal(t, true, row.Metadata[model.LogMetadataKeyEstimatedCharge])
		})
	}
	require.Positive(t, charges["transcription"])
	require.Less(t, charges["three transcriptions"]-charges["transcription"], 100, "the ended turn is rolled over once, not once per later frame")
}
