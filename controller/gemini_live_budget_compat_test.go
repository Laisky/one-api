package controller

import (
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGeminiLiveBudgetPreservesFreeGroups verifies that a genuine free group (zero group ratio) is
// never reserved, never refused and settles at zero even with a zero balance.
func TestGeminiLiveBudgetPreservesFreeGroups(t *testing.T) {
	var frames, bytes atomic.Int64
	env := newLiveBudgetEnv(t, liveBudgetOptions{Free: true}, liveSinkProvider(&frames, &bytes))
	conn := env.connect("")
	sendLiveBurst(conn, liveTextFrame(8192), 30)
	time.Sleep(300 * time.Millisecond)
	require.Empty(t, awaitClose(conn, 200*time.Millisecond), "free sessions are never closed for quota")
	require.Zero(t, env.settled().Quota)
	require.EqualValues(t, 30, frames.Load())
}

// TestGeminiLiveBudgetBoundsInput bursts input into accounts that cannot pay for all of it. An
// unlimited token is still bounded by its owner's balance and never debited itself, and a model
// that only the administrator prices is bounded by the channel's prices.
func TestGeminiLiveBudgetBoundsInput(t *testing.T) {
	for name, tc := range map[string]struct {
		options liveBudgetOptions
		rate    float64
	}{
		"unlimited token": {liveBudgetOptions{UserQuota: 40_000, TokenQuota: 7, Unlimited: true}, liveBudgetTextQuotaPerToken},
		// vertexLivePrices are 1 quota per text token.
		"operator model": {liveBudgetOptions{Balance: 100_000, Model: "operator-configured-live-id"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var frames, bytes atomic.Int64
			env := newLiveBudgetEnv(t, tc.options, liveSinkProvider(&frames, &bytes))
			conn := env.connect("")
			sendLiveBurst(conn, liveTextFrame(8192), 60)
			require.Equal(t, liveQuotaCloseReason, awaitClose(conn, 3*time.Second))
			charged := env.settled().Quota
			require.Positive(t, frames.Load())
			require.Less(t, frames.Load(), int64(60))
			require.LessOrEqual(t, float64(bytes.Load())/4*tc.rate, float64(charged))
			if _, token := liveBalances(t); tc.options.Unlimited {
				require.EqualValues(t, 7, token, "an unlimited token balance is never moved")
			}
		})
	}
}

// TestGeminiLiveBudgetDelayedDuplicateReceiptSettlesOnce verifies a receipt that arrives after the
// client disconnected, preceded by an identical usage snapshot, settles exactly once at the
// measured price and refunds every unused reservation.
func TestGeminiLiveBudgetDelayedDuplicateReceiptSettlesOnce(t *testing.T) {
	receipt := liveReceiptFrame(120, 0, 3, 10, 100, 30)
	usageOnly := `{"usageMetadata":` + strings.SplitN(receipt, `"usageMetadata":`, 2)[1]
	env := newLiveBudgetEnv(t, liveBudgetOptions{Balance: 100_000}, func(conn *websocket.Conn) error {
		if _, _, err := conn.ReadMessage(); err != nil {
			return errors.Wrap(err, "read input")
		}
		if err := writeFrames(conn, liveAudioOutputFrame(1)); err != nil {
			return err
		}
		time.Sleep(300 * time.Millisecond) // The client is gone; the gateway drains.
		if err := writeFrames(conn, usageOnly, receipt); err != nil {
			return err
		}
		_, _, _ = conn.ReadMessage()
		return nil
	})
	conn := env.connect("")
	sendLive(t, conn, liveTextFrame(600))
	_, _, err := conn.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	row := env.settled()
	require.EqualValues(t, math.Ceil(liveReceiptQuota(120, 0, 3, 10, 100, 30)), row.Quota, "the measured receipt is charged once and the rest refunded")
	require.Equal(t, true, row.Metadata["realtime_billing_complete"])
	require.Nil(t, row.Metadata[model.LogMetadataKeyEstimatedCharge])
	require.EqualValues(t, 22500, row.Metadata["realtime_budget_reserved"])
}
