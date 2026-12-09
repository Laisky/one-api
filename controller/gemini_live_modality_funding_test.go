package controller

import (
	"strings"
	"sync"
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
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(frame)))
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
func liveReceipts(receipts ...[2]liveModalities) map[int][][]byte {
	script := map[int][][]byte{}
	for i, receipt := range receipts {
		script[i+1] = [][]byte{liveModalityReceipt(receipt[0], receipt[1])}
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
	const balance = int64(10_000_000)
	receipts := [][2]liveModalities{
		{{Text: 50}, {Audio: 100}},
		{{Text: 60, Audio: 132}, {Audio: 100}},
		{{Text: 70, Audio: 232, Image: 258}, {Audio: 100}},
		{{Text: 80, Audio: 332, Image: 258, Video: 25800}, {Text: 20, Audio: 100}},
		{{Text: 100, Audio: 400, Image: 600, Video: 25800}, {Text: 30, Audio: 120}},
	}
	recorder := newLiveRecorder(balance, balance, liveReceipts(receipts...))
	recorder.final = len(receipts)
	env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: balance, TokenQuota: balance, Group: 1, Model: "gemini-3.8-live",
		Vertex: true, EntryJSON: liveEntryTextAudio}, recorder.serve)
	conn := env.connect()
	for _, frame := range []string{liveTextInput("Hello"), liveAudioInput(1), liveImageChunkInput(64, 64),
		liveVideoFrameInput(7680, 7680), liveMixedTurnInput()} {
		liveExchange(t, conn, frame)
	}
	awaitClose(conn, 2*time.Second)
	env.finish()

	frames, errs := recorder.snapshot()
	require.Empty(t, errs)
	require.Equal(t, []string{"text", "audio", "image", "video", "turn"}, recorder.kinds())
	committedBeforeVideo := boundedVertexTestRates.charge(1, receipts[:3]...)
	require.GreaterOrEqual(t, frames[3].UserDebit, committedBeforeVideo+25800*4-1,
		"the video frame reached the provider only after its cost was reserved")
	require.Greater(t, frames[3].UserDebit, int64(liveTextAudioReservation), "the reservation was extended first")
	for i := 1; i < len(frames); i++ {
		require.GreaterOrEqual(t, frames[i].TokenDebit, frames[i-1].TokenDebit-1, "the reservation only grows during the session")
	}
	want := boundedVertexTestRates.charge(1, receipts...)
	userQuota, tokenQuota := env.balances()
	require.Equal(t, want, balance-userQuota, "every receipt is charged once and the unused reservation refunded")
	require.Equal(t, want, balance-tokenQuota)
	metadata := requireOneLiveConsumeLog(t, env, want)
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
		label, model, entry, setup, refused, reason string
		balance                                     int64
		first                                       [2]liveModalities
		rates                                       liveTestRates
		unpriced                                    bool
	}{
		// The video frame needs ~165,000 quota; the caller holds 102,000.
		{label: "insufficient_quota", model: "gemini-3.8-live", entry: liveEntryTextAudio, balance: liveTextAudioReservation + 30_000,
			refused: liveVideoFrameInput(7680, 7680), reason: liveQuotaCloseReason,
			first: [2]liveModalities{{Text: 50}, {Audio: 100}}, rates: boundedVertexTestRates},
		// A text-only tariff has neither an image nor an audio price to bound it.
		{label: "no_safe_price", model: liveOperatorModel, entry: liveEntryTextOnly, setup: liveTextSetupJSON, balance: 10_000_000,
			refused: liveImageChunkInput(64, 64), reason: liveCloseUnpriceable, unpriced: true,
			first: [2]liveModalities{{Text: 100}, {Text: 100}}, rates: vertexLiveTestRates},
	} {
		t.Run(tc.label, func(t *testing.T) {
			recorder := newLiveRecorder(tc.balance, tc.balance, liveReceipts(tc.first))
			env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: tc.balance, TokenQuota: tc.balance, Group: 1, Model: tc.model,
				Vertex: true, EntryJSON: tc.entry}, recorder.serve)
			var conn *websocket.Conn
			if tc.setup != "" {
				conn = env.connectSetup(tc.setup)
			} else {
				conn = env.connect()
			}
			liveExchange(t, conn, liveTextInput("Hello"))
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(tc.refused)))
			require.Equal(t, tc.reason, awaitClose(conn, 5*time.Second))
			env.finish()
			_, errs := recorder.snapshot()
			require.Empty(t, errs)
			require.Equal(t, []string{"text"}, recorder.kinds(), "the refused operation never reaches the provider")
			want := tc.rates.charge(1, tc.first)
			userQuota, tokenQuota := env.balances()
			require.Equal(t, tc.balance-want, userQuota, "work done before the refusal settles exactly")
			require.Equal(t, tc.balance-want, tokenQuota)
			metadata := requireOneLiveConsumeLog(t, env, want)
			require.Equal(t, true, metadata["realtime_budget_exhausted"])
			if tc.unpriced {
				require.Equal(t, true, metadata["realtime_budget_refused_unpriced_modality"])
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
	usageOnly := []byte(`{"usageMetadata":` + strings.SplitN(string(cumulative), `"usageMetadata":`, 2)[1])
	for _, tc := range []struct {
		label, model, entry, setup, input string
		provider                          [][]byte
		charge                            int64
		estimated                         bool
	}{
		// AUDIO input the tariff cannot price: the measured text alone (400)
		// would be a lower bound, so the funded estimate is kept.
		{label: "unpriced_receipt_modality", model: liveOperatorModel, entry: liveEntryTextOnly, setup: liveTextSetupJSON,
			input:    liveTextInput("Hello"),
			provider: [][]byte{liveModalityReceipt(liveModalities{Text: 100, Audio: 100}, liveModalities{Text: 100})},
			charge:   liveTextOnlyReservation, estimated: true},
		{label: "missing_receipt_after_bounded_image", model: "gemini-3.8-live", entry: liveEntryTextAudio,
			input: liveImageChunkInput(64, 64), provider: [][]byte{liveAudioOutputFrame(1)},
			charge: liveTextAudioReservation, estimated: true},
		{label: "malformed_receipt", model: "gemini-3.8-live", entry: liveEntryTextAudio, input: liveTextInput("Hello"),
			provider: [][]byte{[]byte(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":10,"responseTokenCount":5,"totalTokenCount":99}}`)},
			charge:   liveTextAudioReservation, estimated: true},
		{label: "cumulative_snapshot_then_receipt", model: "gemini-3.8-live", entry: liveEntryTextAudio, input: liveTextInput("Hello"),
			provider: [][]byte{usageOnly, cumulative},
			charge:   boundedVertexTestRates.charge(1, [2]liveModalities{{Text: 50}, {Audio: 100}})},
	} {
		t.Run(tc.label, func(t *testing.T) {
			const balance = int64(10_000_000)
			recorder := newLiveRecorder(balance, balance, map[int][][]byte{1: tc.provider})
			recorder.final = 1
			env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: balance, TokenQuota: balance, Group: 1, Model: tc.model,
				Vertex: true, EntryJSON: tc.entry}, recorder.serve)
			var conn *websocket.Conn
			if tc.setup != "" {
				conn = env.connectSetup(tc.setup)
			} else {
				conn = env.connect()
			}
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(tc.input)))
			awaitClose(conn, 5*time.Second)
			env.finish()
			userQuota, tokenQuota := env.balances()
			require.Equal(t, tc.charge, balance-userQuota)
			require.Equal(t, tc.charge, balance-tokenQuota)
			metadata := requireOneLiveConsumeLog(t, env, tc.charge)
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
	const tokenBalance, userBalance = 200_000, 10_000_000
	recorder := newLiveRecorder(userBalance, tokenBalance, nil)
	env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: userBalance, TokenQuota: tokenBalance, Group: 1,
		Model: "gemini-3.8-live", Vertex: true, EntryJSON: liveEntryTextAudio}, recorder.serve)
	first, second := env.connect(), env.connect()
	var wg sync.WaitGroup
	reasons := make([]string, 2)
	for i, conn := range []*websocket.Conn{first, second} {
		wg.Go(func() {
			sendLiveBurst(conn, liveImageChunkInput(64, 64), 40)
			reasons[i] = awaitClose(conn, 5*time.Second)
		})
	}
	wg.Wait()
	env.finish()
	_, errs := recorder.snapshot()
	require.Empty(t, errs)
	images := int64(len(recorder.kinds()))
	userQuota, tokenQuota := env.balances()
	charged := int64(tokenBalance) - tokenQuota
	require.Equal(t, int64(userBalance)-userQuota, charged, "user and token ledgers move together")
	require.GreaterOrEqual(t, tokenQuota, int64(0), "concurrent sessions never oversubscribe a finite token")
	require.Positive(t, images)
	// Each forwarded image is at least 2,240 tokens at 4 quota/token.
	require.LessOrEqual(t, images*2240*4, charged, "no forwarded image went unfunded")
	require.Equal(t, []string{liveQuotaCloseReason, liveQuotaCloseReason}, reasons)
	var settled int64
	for _, rows := range env.consumeLogs() {
		require.Len(t, rows, 1, "each session settles exactly once")
		settled += int64(rows[0].Quota)
	}
	require.Equal(t, charged, settled)
}
