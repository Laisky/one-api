package controller

import (
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGeminiLiveTextTierSettlement checks persisted operator tariffs through the
// native Vertex Live WebSocket and finite user/token balances.
func TestGeminiLiveTextTierSettlement(t *testing.T) {
	const balance = int64(500_000)
	const baseTariff = `{"ratio":1,"audio":{"prompt_ratio":2,"completion_ratio":2}`
	for _, tc := range []struct {
		name              string
		tierOutput, input int64
		outputRate        int64
		bounded           bool
	}{
		{name: "explicit_tier_above_fallback", tierOutput: 10, input: 100, outputRate: 10},
		{name: "explicit_tier_below_fallback", tierOutput: 2, input: 100, outputRate: 2},
		{name: "explicit_tier_equal_to_fallback", tierOutput: 4, input: 100, outputRate: 4},
		{name: "at_tier_boundary", tierOutput: 10, input: 50, outputRate: 10},
		{name: "below_tier_boundary", tierOutput: 10, input: 40, outputRate: 4, bounded: true},
		{name: "no_tier", input: 100, outputRate: 4, bounded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := baseTariff
			if tc.tierOutput != 0 {
				entry += fmt.Sprintf(`,"tiers":[{"input_token_threshold":50,"ratio":1,"completion_ratio":%d}]`, tc.tierOutput)
			}
			entry += "}"
			const output = int64(100)
			receipt := [2]liveModalities{{Text: tc.input}, {Text: output}}
			recorder := newLiveRecorder(balance, balance, liveReceipts(receipt))
			recorder.final = 1
			env := newLiveBudgetEnv(t, liveBudgetOptions{
				UserQuota: balance, TokenQuota: balance, Group: 1, Model: liveOperatorModel,
				Vertex: true, EntryJSON: entry, FileBacked: true,
			}, recorder.serve)
			conn := env.connectSetup(liveTextSetupJSON)
			// Initial funding covers 3,000 input and output tokens. The small
			// request below needs no extension. Audio input is 2 and the
			// maximum applicable output rate is max(audio 4, tier rate).
			wantAdmission := int64(3000) * (2 + max(4, tc.tierOutput))
			holdUser, holdToken := env.balances()
			request := liveTextInput("Price this text turn")
			liveExchange(t, conn, request)
			awaitClose(conn, 5*time.Second)
			env.finish()

			frames, errs := recorder.snapshot()
			require.Empty(t, errs)
			require.Len(t, frames, 1)
			require.JSONEq(t, request, frames[0].JSON, "the caller's request reaches Vertex intact")
			require.EqualValues(t, 1, env.setups.Load())
			wantCharge := tc.input + output*tc.outputRate
			user, token := env.balances()
			require.Equal(t, wantCharge, balance-user, "settle using the selected text tariff")
			require.Equal(t, wantCharge, balance-token, "settle the finite token at exactly the same price")
			require.Equal(t, wantAdmission, balance-holdUser, "persist admission before sending a turn")
			require.Equal(t, wantAdmission, balance-holdToken)
			require.GreaterOrEqual(t, frames[0].UserDebit, wantCharge, "reserve enough before forwarding")
			require.Equal(t, frames[0].UserDebit, frames[0].TokenDebit)
			metadata := requireOneLiveConsumeLog(t, env, wantCharge)
			reserved, ok := metadata["realtime_budget_reserved"].(float64)
			require.True(t, ok)
			require.EqualValues(t, frames[0].UserDebit, reserved, "the log records the debit seen at dispatch")
			require.Zero(t, metadata["realtime_budget_top_ups"], "one small turn needs no top-up")
			unused := frames[0].UserDebit - wantCharge
			require.Positive(t, unused)
			require.Equal(t, unused, user-(balance-frames[0].UserDebit), "refund unused quota to the user")
			require.Equal(t, unused, token-(balance-frames[0].TokenDebit), "refund unused quota to the finite token")
			require.Equal(t, true, metadata["realtime_billing_complete"])
			if tc.bounded {
				require.Equal(t, "provider_tokens_upper_bound", metadata["billing_source"])
				require.Equal(t, true, metadata[model.LogMetadataKeyEstimatedCharge])
				require.Contains(t, metadata["billing_estimate_reason"], "text_output<audio_output")
			} else {
				require.NotEqual(t, "provider_tokens_upper_bound", metadata["billing_source"])
				require.NotEqual(t, true, metadata[model.LogMetadataKeyEstimatedCharge])
				require.Empty(t, metadata["billing_estimate_reason"])
			}
		})
	}
}

// TestGeminiLiveTextTierTopUp covers successive receipts below and above the
// configured thresholds, including a top-up before an expensive video input.
func TestGeminiLiveTextTierTopUp(t *testing.T) {
	const balance = int64(1_000_000)
	const tariff = `{"ratio":1,"audio":{"prompt_ratio":2,"completion_ratio":2},"image":{"prompt_ratio":6},"tiers":[{"input_token_threshold":50,"ratio":1,"completion_ratio":10},{"input_token_threshold":10000,"ratio":2,"completion_ratio":4}]}`
	recorder := newLiveRecorder(balance, balance, liveReceipts(
		[2]liveModalities{{Text: 40}, {Text: 100}},
		[2]liveModalities{{Text: 100}, {Text: 100}},
		[2]liveModalities{{Video: 25_800}, {Text: 100}},
	))
	recorder.final = 3
	env := newLiveBudgetEnv(t, liveBudgetOptions{
		UserQuota: balance, TokenQuota: balance, Group: 1, Model: liveOperatorModel,
		Vertex: true, EntryJSON: tariff, FileBacked: true,
	}, recorder.serve)
	conn := env.connectSetup(liveTextSetupJSON)
	requests := []string{liveTextInput("First turn"), liveTextInput("Second turn"), liveVideoFrameInput(7680, 7680)}
	for _, request := range requests {
		liveExchange(t, conn, request)
	}
	awaitClose(conn, 5*time.Second)
	env.finish()

	frames, errs := recorder.snapshot()
	require.Empty(t, errs)
	require.Len(t, frames, len(requests))
	for i, frame := range frames {
		require.JSONEq(t, requests[i], frame.JSON)
		require.Equal(t, frame.UserDebit, frame.TokenDebit)
	}
	// The first turn has no authored output rate; the next two do. The last
	// input pays the video multiplier of 6 at the third band's input rate of 2.
	const wantCharge = 40 + 100*4 + 100 + 100*10 + 25_800*2*6 + 100*2*4
	user, token := env.balances()
	require.EqualValues(t, wantCharge, balance-user)
	require.EqualValues(t, wantCharge, balance-token)
	require.Greater(t, frames[2].UserDebit, frames[0].UserDebit, "extend the hold before forwarding the expensive input")
	require.GreaterOrEqual(t, frames[2].UserDebit, int64(wantCharge-100*2*4), "pre-fund prior receipts and the observed video input")
	metadata := requireOneLiveConsumeLog(t, env, wantCharge)
	require.Equal(t, true, metadata["realtime_billing_complete"])
	require.Contains(t, metadata["billing_estimate_reason"], "text_output<audio_output", "the first turn really used the audio bound")
	topUps, ok := metadata["realtime_budget_top_ups"].(float64)
	require.True(t, ok)
	require.Positive(t, topUps)
	reserved, ok := metadata["realtime_budget_reserved"].(float64)
	require.True(t, ok)
	require.GreaterOrEqual(t, int64(reserved), frames[2].UserDebit)
	require.Positive(t, int64(reserved)-wantCharge)
}

// TestGeminiLiveTextTierAdmissionRefusesShortBalance ensures that a balance
// falling one quota unit short of the initial hold does not reach Vertex.
func TestGeminiLiveTextTierAdmissionRefusesShortBalance(t *testing.T) {
	const tariff = `{"ratio":1,"audio":{"prompt_ratio":2,"completion_ratio":2},"tiers":[{"input_token_threshold":50,"ratio":1,"completion_ratio":10}]}`
	// A 3,000-token allowance each way and rates 2 in and 10 out need 36,000.
	for _, tc := range []struct {
		name, errorType string
		user, token     int64
	}{
		{name: "user", errorType: "insufficient_quota", user: 35_999, token: 36_000},
		{name: "finite_token", errorType: "pre_consume_failed", user: 36_000, token: 35_999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := newLiveRecorder(tc.user, tc.token, nil)
			env := newLiveBudgetEnv(t, liveBudgetOptions{
				UserQuota: tc.user, TokenQuota: tc.token, Group: 1, Model: liveOperatorModel,
				Vertex: true, EntryJSON: tariff, FileBacked: true,
			}, recorder.serve)
			conn, response, err := websocket.DefaultDialer.Dial(env.gateway, http.Header{"Authorization": []string{"Bearer caller-fixture"}})
			if conn != nil {
				require.NoError(t, conn.Close())
			}
			if response != nil && response.Body != nil {
				defer func() { require.NoError(t, response.Body.Close()) }()
			}
			require.Error(t, err, "reservation failed before the session opened")
			require.NotNil(t, response)
			require.Equal(t, http.StatusForbidden, response.StatusCode)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Contains(t, string(body), tc.errorType)
			env.finish()
			require.Zero(t, env.dials.Load(), "no provider connection for an unfunded session")
			user, token := env.balances()
			require.Equal(t, tc.user, user, "no partial user debit")
			require.Equal(t, tc.token, token, "no partial token debit")
			for _, rows := range env.consumeLogs() {
				require.Empty(t, rows, "rejected sessions are not billed")
			}
		})
	}
}
