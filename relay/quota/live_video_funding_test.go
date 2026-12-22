package quota_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestLiveFundingPricesGeneratedVideo funds avatar video at the channel's video price and
// refuses it without one. $1 per million input tokens is 0.5 quota per token.
func TestLiveFundingPricesGeneratedVideo(t *testing.T) {
	const name = "gemini-3.8-live"
	video := realtime.Estimate{OutputVideo: 1_000}
	plain, err := quota.NewLiveFunding("gemini-live-2.5-flash-native-audio", nil, &vertexai.Adaptor{}, time.Now())
	require.NoError(t, err)
	_, err = plain.Estimate(video, 1)
	require.ErrorIs(t, err, realtime.ErrUnpriceableInput)

	configs := map[string]modelcfg.ModelConfigLocal{name: {Ratio: 0.5, CompletionRatio: 4,
		Audio: &modelcfg.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 4}, Video: &modelcfg.VideoPricingLocal{OutputTokenRatio: 60}}}
	priced, err := quota.NewLiveFunding(name, configs, &vertexai.Adaptor{}, time.Now())
	require.NoError(t, err)
	hold, err := priced.Estimate(video, 2)
	require.NoError(t, err)
	require.EqualValues(t, 1_000*0.5*60*2, hold)
	both, err := priced.Estimate(realtime.Estimate{OutputVideo: 1_000, Text: 100}, 2)
	require.NoError(t, err)
	require.Equal(t, hold+100, both)
	_, err = priced.Estimate(realtime.Estimate{OutputVideo: 1 << 41}, 1)
	require.ErrorIs(t, err, realtime.ErrQuotaOverflow)
}
