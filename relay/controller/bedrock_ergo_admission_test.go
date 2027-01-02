package controller

import (
	"math"
	"testing"
	"time"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/stretchr/testify/require"
)

func TestBedrockErgoAdmissionFundsImplicitWrite(t *testing.T) {
	for _, tc := range []struct {
		id                   string
		input, write, output float64
		local                map[string]model.ModelConfigLocal
	}{
		{utils.ErgoGlobal, 1, 1.25, 3, nil},
		{utils.ErgoUS, 1.1, 1.375, 3.3, nil},
		{utils.ErgoGlobal, 2, 4, 6, map[string]model.ModelConfigLocal{utils.ErgoGlobal: {Ratio: 2 * ratio.MilliTokensUsd, CompletionRatio: 3, CacheWrite5mRatio: 4 * ratio.MilliTokensUsd, CachedInputRatio: .1 * ratio.MilliTokensUsd}}},
	} {
		m := &metalib.Meta{ChannelType: channeltype.AwsClaude, APIType: channeltype.ToAPIType(channeltype.AwsClaude), ActualModelName: tc.id, Mode: relaymode.ChatCompletions, StartTime: time.Now()}
		req := &relaymodel.GeneralOpenAIRequest{Model: tc.id, MaxTokens: 1000}
		contract := promptCacheContractFor(m, tc.id)
		require.True(t, contract.meteredAutomaticWrites())
		require.False(t, contract.forwardsPromptCacheOptions())
		quote, cache, err := estimatePreConsumedQuotaWithCachePolicy(req, &relaymodel.Usage{PromptTokens: 20_000}, attemptPrices{modelRatio: tc.input * ratio.MilliTokensUsd, completionRatio: tc.output / tc.input, groupRatio: 1, configs: tc.local}, m, req)
		require.NoError(t, err)
		require.Equal(t, promptCacheAdmission{write5m: true}, cache)
		want := int64(math.Ceil((20_000*tc.write + float64(config.PreConsumedQuota)*tc.input + 1000*tc.output) * ratio.MilliTokensUsd))
		require.Equal(t, want, quote, tc.id)
	}
}
