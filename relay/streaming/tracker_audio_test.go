package streaming

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestQuotaTrackerChargesSpeech verifies the interim charge of a spoken answer. The
// tariff costs 1 quota per text token, 2 as output, 8 per audio token and 24 as output,
// and one second of the streamed 24 kHz 16-bit speech is 20 tokens. Parameter t reports
// failures.
func TestQuotaTrackerChargesSpeech(t *testing.T) {
	t.Parallel()
	const reserved = 1_000_000
	configs := map[string]model.ModelConfigLocal{"spoken": {Ratio: 1, CompletionRatio: 2,
		Audio: &model.AudioPricingLocal{PromptRatio: 8, CompletionRatio: 3}}}
	tracker := NewQuotaTracker(QuotaTrackerParams{ModelName: "spoken", ModelRatio: 1, GroupRatio: 1, PromptTokens: 100,
		PreConsumedQuota: reserved, ChannelModelConfigs: configs,
		RequestAudio: relaymodel.RequestAudio{Input: true, InputTokens: 60, Output: true},
		TokenCounter: func(text, _ string) int { return len(text) }})
	// The tracker charges only what the reservation does not cover, so it is taken away
	// for the comparison.
	charged := func() int64 {
		tracker.params.PreConsumedQuota = 0
		defer func() { tracker.params.PreConsumedQuota = reserved }()
		return tracker.computeTargetQuotaLocked()
	}
	say := func(delta map[string]any) {
		encoded, err := json.Marshal(delta)
		require.NoError(t, err)
		var message relaymodel.Message
		require.NoError(t, json.Unmarshal(encoded, &message))
		require.NoError(t, tracker.ObserveMessages([]relaymodel.Message{message}, nil))
	}
	halfSecond := make([]byte, 24_000)
	say(map[string]any{"audio": map[string]any{"transcript": "hi"}})
	require.EqualValues(t, 40+60*8+2*2, charged())
	say(map[string]any{"audio": map[string]any{"data": halfSecond}})
	say(map[string]any{"audio": map[string]any{"data": halfSecond}})
	require.EqualValues(t, 40+60*8+2*2+20*24, charged())

	observed := tracker.UsageSnapshot()
	require.Equal(t, 22, observed.CompletionTokens)
	require.Equal(t, 20, observed.CompletionTokensDetails.AudioTokens)
	require.Equal(t, 2, observed.CompletionTokensDetails.TextTokens)
	require.Equal(t, 60, observed.PromptTokensDetails.AudioTokens)
	require.Equal(t, "stream_usage_not_reported", observed.BillingEstimateReason)

	// The provider's counts replace the estimate.
	tracker.UpdateFinalUsage(&relaymodel.Usage{PromptTokens: 100, CompletionTokens: 30, TotalTokens: 130,
		PromptTokensDetails:     &relaymodel.UsagePromptTokensDetails{TextTokens: 50, AudioTokens: 50},
		CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{TextTokens: 5, AudioTokens: 25}})
	require.EqualValues(t, 50+50*8+5*2+25*24, charged())
}
