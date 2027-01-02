package utils

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestErgoTargetExplicitScope(t *testing.T) {
	for _, tc := range []struct {
		model, override, region, want string
		valid                         bool
	}{
		{ErgoGlobal, "", "ca-central-1", ErgoGlobal, true},
		{ErgoUS, "", "us-east-2", ErgoUS, true},
		{ErgoUS, ErgoGlobal, "us-east-1", "", false},
		{ErgoUS, "", "ca-central-1", "", false},
		{ErgoGlobal, "", "ap-east-1", "", false},
		{ErgoGlobal, "", "me-central-1", "", false},
		{ErgoGlobal, "arn:aws:bedrock:us-east-1:123456789012:inference-profile/global.amazon.ergo-1.0", "us-east-1", "arn:aws:bedrock:us-east-1:123456789012:inference-profile/global.amazon.ergo-1.0", true},
		{ErgoGlobal, "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/opaque", "us-east-1", "", false},
		{"amazon.ergo-1.0", "", "us-east-1", "", false},
	} {
		got, err := ErgoTarget(tc.model, tc.override, tc.region)
		if tc.valid {
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		} else {
			require.Error(t, err)
		}
	}
}
func TestErgoReceiptTypedCache(t *testing.T) {
	for _, total := range []int32{18, 118} {
		r := &types.TokenUsage{InputTokens: aws.Int32(11), OutputTokens: aws.Int32(7), TotalTokens: aws.Int32(total), CacheReadInputTokens: aws.Int32(80), CacheWriteInputTokens: aws.Int32(20), CacheDetails: []types.CacheDetail{{InputTokens: aws.Int32(20), Ttl: types.CacheTTL("30m")}}}
		got, ok := ErgoConverseReceipt(r)
		require.True(t, ok)
		require.Equal(t, 111, got.PromptTokens)
		require.Equal(t, 20, got.CacheWrite5mTokens)
		require.Equal(t, 80, got.PromptTokensDetails.CachedTokens)
		r.CacheDetails[0].InputTokens = aws.Int32(21)
		_, ok = ErgoConverseReceipt(r)
		require.False(t, ok)
	}
	r := &types.TokenUsage{InputTokens: aws.Int32(11), OutputTokens: aws.Int32(7), TotalTokens: aws.Int32(18)}
	got, ok := ErgoConverseReceipt(r)
	require.True(t, ok)
	require.Equal(t, 11, got.PromptTokens)
	r.CacheWriteInputTokens = aws.Int32(-1)
	_, ok = ErgoConverseReceipt(r)
	require.False(t, ok)
}
