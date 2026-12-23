package streaming

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestQuotaTrackerSkipsOnlyFundedOutput streams answers of several tariffs and checks, for
// every observation whose price the tracker does not calculate, that the reservation covers
// it. The discount tariff is cheaper per token once an answer is long, so that the price of a
// longer answer says nothing about a shorter one. Parameter t reports failures.
func TestQuotaTrackerSkipsOnlyFundedOutput(t *testing.T) {
	t.Parallel()
	configs := map[string]model.ModelConfigLocal{
		"flat":     {Ratio: 1, CompletionRatio: 5},
		"prompt":   {Ratio: 1, CompletionRatio: 5, Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 50, Ratio: 2, CompletionRatio: 4}}},
		"discount": {Ratio: 1, CompletionRatio: 5, Tiers: []model.ModelRatioTierLocal{{OutputTokenThreshold: 700, Ratio: 0.1, CompletionRatio: 5}}},
	}
	for name, skips := range map[string]bool{"flat": true, "prompt": true, "discount": false} {
		for _, step := range []int{1, 3, 50} {
			tracker := NewQuotaTracker(QuotaTrackerParams{ModelName: name, ModelRatio: 1, GroupRatio: 1, PromptTokens: 100,
				PreConsumedQuota: 3000, ChannelModelConfigs: configs})
			skipped := 0
			for tracker.completionSum < 3000 {
				observed, funded := tracker.completionSum, tracker.funded
				tracker.completionSum += step
				excess := tracker.computeTargetQuotaLocked()
				tracker.completionSum = observed
				if observed+step <= funded {
					skipped++
					require.Zero(t, excess, "%s: output %d", name, observed+step)
				}
				if excess > 0 {
					break
				}
				require.NoError(t, tracker.RecordCompletionTokens(step))
			}
			require.Positive(t, tracker.completionSum)
			require.Equal(t, skips, skipped > 0, "%s in steps of %d", name, step)
		}
	}
}

// TestQuotaTrackerPricesSpeech checks that funds known to cover text are not used for speech,
// which costs more per token. Parameter t reports failures.
func TestQuotaTrackerPricesSpeech(t *testing.T) {
	t.Parallel()
	tracker := NewQuotaTracker(QuotaTrackerParams{ModelName: "spoken", ModelRatio: 1, GroupRatio: 1, PreConsumedQuota: 1_000_000,
		ChannelModelConfigs: map[string]model.ModelConfigLocal{"spoken": {Ratio: 1, CompletionRatio: 2,
			Audio: &model.AudioPricingLocal{PromptRatio: 8, CompletionRatio: 3}}}})
	require.NoError(t, tracker.RecordCompletionTokens(1))
	require.Greater(t, tracker.funded, tracker.completionSum)
	require.NoError(t, tracker.recordOutput(0, speechBytesPerSecond))
	require.NoError(t, tracker.RecordCompletionTokens(1))
	require.Zero(t, tracker.funded)
}
