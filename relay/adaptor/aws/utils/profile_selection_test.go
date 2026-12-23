package utils

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// everyCommercialRegion lists the source Regions of AWS's model cards from Claude Opus 4.7 on.
var everyCommercialRegion = []string{
	"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "ca-west-1",
	"eu-central-1", "eu-central-2", "eu-north-1", "eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3",
	"ap-east-2", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1", "ap-south-2",
	"ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4", "ap-southeast-5", "ap-southeast-6", "ap-southeast-7",
	"il-central-1", "me-central-1", "me-south-1", "af-south-1", "sa-east-1", "mx-central-1",
}

// TestConvertModelID2CrossRegionProfile checks which inference profile a model is called
// through from a Region: the global one where AWS offers it, else the one of the
// geography, else the bare model ID.
func TestConvertModelID2CrossRegionProfile(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		model, prefix string
		regions       []string
	}{
		{"anthropic.claude-3-haiku-20240307-v1:0", "us.", []string{"us-east-1", "ca-central-1", "sa-east-1"}},
		{"anthropic.claude-3-haiku-20240307-v1:0", "us-gov.", []string{"us-gov-east-1", "us-gov-west-1"}},
		{"anthropic.claude-3-haiku-20240307-v1:0", "", []string{"unknown-region-1"}},
		{"anthropic.claude-3-sonnet-20240229-v1:0", "eu.", []string{"eu-west-1", "eu-central-1"}},
		{"anthropic.claude-3-5-sonnet-20240620-v1:0", "apac.", []string{"ap-southeast-1", "ap-southeast-2", "ap-northeast-1"}},
		{"anthropic.claude-sonnet-4-20250514-v1:0", "global.", []string{"us-west-2"}},
		{"anthropic.claude-sonnet-4-20250514-v1:0", "eu.", []string{"eu-central-1"}},
		{"anthropic.claude-haiku-4-5-20251001-v1:0", "global.", []string{"ap-northeast-1"}},
		{"anthropic.claude-sonnet-4-5-20250929-v1:0", "global.", []string{"ap-southeast-2"}},
		{"anthropic.claude-sonnet-4-6", "global.", []string{"us-east-1"}},
		{"anthropic.claude-sonnet-5", "global.", []string{"us-east-1"}},
		{"anthropic.claude-opus-4-5-20251101-v1:0", "global.", []string{"us-east-1", "us-west-2", "eu-west-1", "ap-northeast-1", "ap-southeast-1", "ap-southeast-2", "sa-east-1", "ca-central-1"}},
		{"anthropic.claude-opus-4-6-v1", "global.", []string{"us-east-1"}},
		{"anthropic.claude-opus-4-7", "global.", everyCommercialRegion},
		{"anthropic.claude-opus-5", "global.", everyCommercialRegion},
		{"anthropic.claude-fable-5", "global.", everyCommercialRegion},
		{"anthropic.claude-fable-5-1", "global.", everyCommercialRegion},
		{"anthropic.claude-mythos-5-1", "global.", everyCommercialRegion},
		{"anthropic.claude-fable-5-2", "global.", everyCommercialRegion},
		{"anthropic.claude-mythos-5-2", "global.", everyCommercialRegion},
		{"anthropic.claude-sonnet-5-5", "global.", everyCommercialRegion},
		{"anthropic.claude-sonnet-5-5", "", []string{"us-gov-east-1", "us-gov-west-1", "cn-north-1", "unknown-region"}},
		{"anthropic.claude-fable-5-2", "", []string{"us-gov-east-1"}},
		{"anthropic.claude-mythos-5-2", "", []string{"us-gov-east-1"}},
		// An already selected profile stays.
		{"global.anthropic.claude-sonnet-5-5", "", everyCommercialRegion},
		{"global.anthropic.claude-fable-5-2", "", []string{"us-east-1"}},
		{"us.anthropic.claude-fable-5-2", "", []string{"us-east-1"}},
		{"unsupported.model-v1:0", "", []string{"us-east-1"}},
	} {
		for _, region := range tt.regions {
			require.Equal(t, tt.prefix+tt.model, ConvertModelID2CrossRegionProfile(context.Background(), tt.model, region), region)
		}
	}
}

// TestRegionPrefixes checks the geographies of the Regions, best first.
func TestRegionPrefixes(t *testing.T) {
	t.Parallel()
	for prefix, regions := range map[string][]string{
		"us":     {"us-east-1", "us-west-2", "ca-central-1", "sa-east-1"},
		"us-gov": {"us-gov-east-1", "us-gov-west-1"},
		"eu":     {"eu-west-1", "eu-central-1"},
		"apac":   {"ap-southeast-1", "ap-northeast-2", "ap-south-1"},
	} {
		for _, region := range regions {
			require.Equal(t, []string{prefix}, regionPrefixes(region), region)
		}
	}
	require.Equal(t, []string{"jp", "apac"}, regionPrefixes("ap-northeast-1"))
	require.Equal(t, []string{"jp", "apac"}, regionPrefixes("ap-northeast-3"))
	require.Equal(t, []string{"apac", "au"}, regionPrefixes("ap-southeast-2"))
	require.Equal(t, []string{"apac", "au"}, regionPrefixes("ap-southeast-4"))
	require.Empty(t, regionPrefixes("unknown-region-1"))
}

// TestPublishedGeographies checks that no profile is listed that AWS does not publish.
func TestPublishedGeographies(t *testing.T) {
	t.Parallel()
	for _, profile := range CrossRegionInferences {
		require.Regexp(t, `^(us|us-gov|eu|apac|ca|jp|au)\.`, profile)
	}
	for model, published := range map[string][]string{
		"anthropic.claude-fable-5-2":  {"us"},
		"anthropic.claude-mythos-5-2": {"us"},
		"anthropic.claude-sonnet-5-5": nil,
	} {
		listed := slices.DeleteFunc([]string{"us", "us-gov", "eu", "apac", "ca", "jp", "au"}, func(geography string) bool {
			return !slices.Contains(CrossRegionInferences, geography+"."+model)
		})
		require.ElementsMatch(t, published, listed, model)
	}
	require.True(t, RequiresInferenceProfile("anthropic.claude-fable-5-2"))
	require.True(t, RequiresInferenceProfile("anthropic.claude-mythos-5-2"))
}
