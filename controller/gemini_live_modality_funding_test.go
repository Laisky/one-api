package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// boundedVertexTestRates price liveEntryTextAudio: no image price, so image and
// video input bill at the audio input rate (the published upper bound).
var boundedVertexTestRates = liveTestRates{Text: 1, OutputText: 3, Audio: 4, OutputAudio: 20, Visual: 4}

// liveTextAudioReservation is the admission reservation of liveEntryTextAudio:
// 3,000 audio tokens each way (120 s at 25 tokens/s) at 4 and 20 quota/token.
const liveTextAudioReservation = 3000*4 + 3000*20

// liveTextOnlyReservation is the admission reservation of liveEntryTextOnly:
// the same allowance as text, at 1 and 3 quota/token.
const liveTextOnlyReservation = 3000*1 + 3000*3

// liveExchange sends one client frame and reads until its receipt arrives.
// Parameters: t owns assertions, conn is the client and frame the input.
// Returns: none.
func liveExchange(t *testing.T, conn *websocket.Conn, frame string) {
	t.Helper()
	sendLive(t, conn, frame)
	for {
		_, data, err := conn.ReadMessage()
		require.NoError(t, err)
		if strings.Contains(string(data), "usageMetadata") {
			return
		}
	}
}

// liveReceipts maps 1-based client frame counts to the receipt sent after each.
// Parameters: receipts are prompt/response pairs. Returns: the script.
func liveReceipts(receipts ...[2]liveModalities) map[int][]string {
	script := map[int][]string{}
	for i, receipt := range receipts {
		script[i+1] = []string{liveModalityReceipt(receipt[0], receipt[1])}
	}
	return script
}

// TestGeminiLiveModalityTransitionsFundBeforeDispatch runs one Vertex session
// that moves text -> audio -> image -> video -> a mixed turn under a tariff
// without an image price. Every operation must reach the provider only after
// the durable reservation covers it: the 7680x7680 video frame (25,800 tokens
// at the audio-input upper bound, 103,200 quota) exceeds the admission
// reservation, so a top-up must precede its dispatch. The session settles once
// at the hand-computed charge, labelled as an upper bound, and refunds the rest.
func TestGeminiLiveModalityTransitionsFundBeforeDispatch(t *testing.T) {
	receipts := [][2]liveModalities{
		{{Text: 50}, {Audio: 100}},
		{{Text: 60, Audio: 132}, {Audio: 100}},
		{{Text: 70, Audio: 232, Image: 258}, {Audio: 100}},
		{{Text: 80, Audio: 332, Image: 258, Video: 25800}, {Text: 20, Audio: 100}},
		{{Text: 100, Audio: 400, Image: 600, Video: 25800}, {Text: 30, Audio: 120}},
	}
	env := newLiveBudgetEnv(t, liveBudgetOptions{Balance: 10_000_000, Model: liveOperatorModel, Vertex: true, Entry: liveEntryTextAudio,
		Script: liveReceipts(receipts...), Final: len(receipts)}, nil)
	conn := env.connect("")
	for _, frame := range []string{liveTextInput("Hello"), liveAudioInput(1), liveImageChunkInput(64, 64),
		liveVideoFrameInput(7680, 7680), liveMixedTurnInput()} {
		liveExchange(t, conn, frame)
	}
	awaitClose(conn, 2*time.Second)
	row := env.settled()
	frames := env.received()
	require.Equal(t, []string{"text", "audio", "image", "video", "turn"}, env.kinds())
	committedBeforeVideo := boundedVertexTestRates.charge(1, receipts[:3]...)
	require.GreaterOrEqual(t, frames[3].UserDebit, committedBeforeVideo+25800*4-1,
		"the video frame reached the provider only after its cost was reserved")
	require.Greater(t, frames[3].UserDebit, int64(liveTextAudioReservation), "the reservation was extended first")
	for i := 1; i < len(frames); i++ {
		require.GreaterOrEqual(t, frames[i].TokenDebit, frames[i-1].TokenDebit-1, "the reservation only grows during the session")
	}
	require.Equal(t, boundedVertexTestRates.charge(1, receipts...), int64(row.Quota), "every receipt is charged once and the unused reservation refunded")
	metadata := row.Metadata
	require.Contains(t, metadata["billing_estimate_reason"], "visual_input<audio_input")
	require.Equal(t, true, metadata["realtime_billing_complete"])
	topUps, ok := metadata["realtime_budget_top_ups"].(float64)
	require.True(t, ok)
	require.Positive(t, topUps, "the video frame required an extension before dispatch")
}

// TestGeminiLiveNewModalityRefusedBeforeDispatch verifies that a modality
// introduced mid-session is never forwarded when its extra cost cannot be
// funded or it has no safe price, while the work already done settles at its
// exact price. Parameters: t owns the test. Returns: none.
func TestGeminiLiveNewModalityRefusedBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		label, entry, setup, refused, reason string
		balance                              int64
		first                                [2]liveModalities
		rates                                liveTestRates
		unpriced                             bool
	}{
		// The video frame needs ~165,000 quota; the caller holds 102,000.
		{label: "insufficient_quota", entry: liveEntryTextAudio, balance: liveTextAudioReservation + 30_000,
			refused: liveVideoFrameInput(7680, 7680), reason: liveQuotaCloseReason,
			first: [2]liveModalities{{Text: 50}, {Audio: 100}}, rates: boundedVertexTestRates},
		// A text-only tariff has neither an image nor an audio price to bound it.
		{label: "no_safe_price", entry: liveEntryTextOnly, setup: liveTextSetupJSON, balance: 10_000_000,
			refused: liveImageChunkInput(64, 64), reason: liveCloseUnpriceable, unpriced: true,
			first: [2]liveModalities{{Text: 100}, {Text: 100}}, rates: vertexLiveTestRates},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newLiveBudgetEnv(t, liveBudgetOptions{Balance: tc.balance, Model: liveOperatorModel, Vertex: true, Entry: tc.entry,
				Script: liveReceipts(tc.first)}, nil)
			conn := env.connect(tc.setup)
			liveExchange(t, conn, liveTextInput("Hello"))
			sendLive(t, conn, tc.refused)
			require.Equal(t, tc.reason, awaitClose(conn, 5*time.Second))
			row := env.settled()
			require.Equal(t, []string{"text"}, env.kinds(), "the refused operation never reaches the provider")
			require.Equal(t, tc.rates.charge(1, tc.first), int64(row.Quota), "work done before the refusal settles exactly")
			require.Equal(t, true, row.Metadata["realtime_budget_exhausted"])
			if tc.unpriced {
				require.Equal(t, true, row.Metadata["realtime_budget_refused_unpriced_modality"])
			}
		})
	}
}

// TestGeminiLiveIncompleteTariffSettlement covers settlement edge cases under
// incomplete tariffs: a receipt reporting a modality the tariff cannot price,
// a missing receipt after upper-bound image work, a malformed receipt and a
// cumulative usage snapshot followed by its final receipt. Ambiguous evidence
// keeps the funded estimate (never a lower bound); measured receipts settle
// exactly once. Parameters: t owns the test. Returns: none.
func TestGeminiLiveIncompleteTariffSettlement(t *testing.T) {
	cumulative := liveModalityReceipt(liveModalities{Text: 50}, liveModalities{Audio: 100})
	usageOnly := `{"usageMetadata":` + strings.SplitN(cumulative, `"usageMetadata":`, 2)[1]
	for _, tc := range []struct {
		label, entry, setup, input string
		provider                   []string
		charge                     int64
		estimated                  bool
	}{
		// AUDIO input the tariff cannot price: the measured text alone (400)
		// would be a lower bound, so the funded estimate is kept.
		{label: "unpriced_receipt_modality", entry: liveEntryTextOnly, setup: liveTextSetupJSON,
			input:    liveTextInput("Hello"),
			provider: []string{liveModalityReceipt(liveModalities{Text: 100, Audio: 100}, liveModalities{Text: 100})},
			charge:   liveTextOnlyReservation, estimated: true},
		{label: "missing_receipt_after_bounded_image", entry: liveEntryTextAudio,
			input: liveImageChunkInput(64, 64), provider: []string{liveAudioOutputFrame(1)},
			charge: liveTextAudioReservation, estimated: true},
		{label: "malformed_receipt", entry: liveEntryTextAudio, input: liveTextInput("Hello"),
			provider: []string{`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":10,"responseTokenCount":5,"totalTokenCount":9}}`},
			charge:   liveTextAudioReservation, estimated: true},
		{label: "cumulative_snapshot_then_receipt", entry: liveEntryTextAudio, input: liveTextInput("Hello"),
			provider: []string{usageOnly, cumulative},
			charge:   boundedVertexTestRates.charge(1, [2]liveModalities{{Text: 50}, {Audio: 100}})},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newLiveBudgetEnv(t, liveBudgetOptions{Balance: 10_000_000, Model: liveOperatorModel, Vertex: true, Entry: tc.entry,
				Script: map[int][]string{1: tc.provider}, Final: 1}, nil)
			conn := env.connect(tc.setup)
			sendLive(t, conn, tc.input)
			awaitClose(conn, 5*time.Second)
			row := env.settled()
			require.EqualValues(t, tc.charge, row.Quota)
			metadata := row.Metadata
			if tc.estimated {
				require.Equal(t, true, metadata[model.LogMetadataKeyEstimatedCharge], "an ambiguous charge is labelled as an estimate")
				require.Equal(t, false, metadata["realtime_billing_complete"])
				return
			}
			require.Nil(t, metadata[model.LogMetadataKeyEstimatedCharge])
			require.Equal(t, true, metadata["realtime_billing_complete"])
		})
	}
}

// TestGeminiLiveBoundedImageConcurrentSessionsCannotOversubscribe runs two
// sessions on one finite token that both burst images priced at the audio
// upper bound. Concurrent funding decisions must never forward an image the
// shared balance has not reserved, and each session settles exactly once.
// Parameters: t owns the test. Returns: none.
func TestGeminiLiveBoundedImageConcurrentSessionsCannotOversubscribe(t *testing.T) {
	env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: 10_000_000, TokenQuota: 200_000, Model: liveOperatorModel, Vertex: true, Entry: liveEntryTextAudio}, nil)
	charged := burstTwoLiveSessions(t, env, liveImageChunkInput(64, 64), 40)
	images := int64(len(env.kinds()))
	require.Positive(t, images)
	// Each forwarded image is at least 2,240 tokens at 4 quota/token.
	require.LessOrEqual(t, images*2240*4, charged, "no forwarded image went unfunded")
}
