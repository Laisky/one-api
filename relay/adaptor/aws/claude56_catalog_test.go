package aws

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	claude "github.com/Laisky/one-api/relay/adaptor/aws/claude"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// TestClaude56BedrockCatalogAndProfiles checks discovery, Global Standard
// pricing (AWS Price List, 2026-12-21) and inference-profile routing for the
// Claude 5.6 models. Neither model supports in-Region invocation, so a Region
// without a published profile must fail closed instead of sending the base ID.
// It takes a test handle and returns nothing; no credentials are used.
func TestClaude56BedrockCatalogAndProfiles(t *testing.T) {
	t.Parallel()
	globalRegions := []string{
		"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "ca-west-1",
		"eu-central-1", "eu-central-2", "eu-north-1", "eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3",
		"ap-east-2", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1", "ap-south-2",
		"ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4", "ap-southeast-5", "ap-southeast-6", "ap-southeast-7",
		"il-central-1", "me-central-1", "me-south-1", "af-south-1", "sa-east-1", "mx-central-1",
	}
	for _, tc := range []struct {
		id, native                      string
		input, output, read, five, hour float64
		geo                             []string
	}{
		{"claude-opus-5-6", "anthropic.claude-opus-5-6", 4, 20, .2, 5, 8, []string{"global", "us"}},
		{"claude-sonnet-5-6", "anthropic.claude-sonnet-5-6", 2, 10, .1, 2.5, 4, []string{"global", "us"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			a := &Adaptor{}
			require.Contains(t, a.GetModelList(), tc.id)
			require.NotNil(t, GetAdaptor(tc.id))
			require.True(t, IsClaudeModel(tc.id))
			require.Equal(t, tc.native, claude.AwsModelIDMap[tc.id])
			cfg, ok := a.GetDefaultModelPricing()[tc.id]
			require.True(t, ok)
			require.InDelta(t, tc.input*ratio.MilliTokensUsd, cfg.Ratio, 1e-12)
			require.InDelta(t, tc.output*ratio.MilliTokensUsd, cfg.Ratio*cfg.CompletionRatio, 1e-12)
			require.InDelta(t, tc.read*ratio.MilliTokensUsd, cfg.CachedInputRatio, 1e-12)
			require.InDelta(t, tc.five*ratio.MilliTokensUsd, cfg.CacheWrite5mRatio, 1e-12)
			require.InDelta(t, tc.hour*ratio.MilliTokensUsd, cfg.CacheWrite1hRatio, 1e-12)
			require.Equal(t, "medium", cfg.DefaultReasoningEffort)

			require.ElementsMatch(t, globalRegions, utils.GlobalProfileSourceRegions[tc.native])
			for _, region := range globalRegions {
				require.Equal(t, "global."+tc.native, utils.ConvertModelID2CrossRegionProfile(context.Background(), tc.native, region))
			}
			for _, prefix := range tc.geo {
				require.Contains(t, utils.CrossRegionInferences, prefix+"."+tc.native)
			}
			for _, prefix := range []string{"eu", "apac", "jp", "au", "ca", "us-gov"} {
				require.NotContains(t, utils.CrossRegionInferences, prefix+"."+tc.native, "do not manufacture unpublished profile IDs")
			}
			require.True(t, utils.RequiresInferenceProfile(tc.native))
			for _, region := range []string{"us-gov-west-1", "cn-north-1"} {
				require.Equal(t, tc.native, utils.ConvertModelID2CrossRegionProfile(context.Background(), tc.native, region),
					"without a published profile the resolver returns the base ID, which the Invoke path refuses")
			}
		})
	}
}
