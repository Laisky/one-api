package aws

import (
	"strings"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	awsClaude "github.com/Laisky/one-api/relay/adaptor/aws/claude"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

const (
	// claudeRegionalMultiplier is the published factor of Bedrock's regional
	// endpoints and geographic inference profiles over the global price of Claude
	// 4.5 and later models.
	// https://platform.claude.com/docs/en/about-claude/pricing#cloud-platform-pricing
	claudeRegionalMultiplier = 1.1
	// claudeGovCloudMultiplier is the factor of AWS GovCloud (US) over the global
	// price of Claude models.
	// https://aws.amazon.com/bedrock/pricing/
	claudeGovCloudMultiplier = 1.2
)

var _ adaptor.ResidencyPricer = (*Adaptor)(nil)

// ResidencyMultiplier implements adaptor.ResidencyPricer for Claude models from
// the inference profile the request is sent to. Parameters: m is the request
// metadata. Returns: 1 for a global profile, for other model families, and for a
// Claude 5.2 profile override, whose complete operator tariff already states the
// price of that profile. A target whose location cannot be read is priced at the
// highest factor that can apply to it.
func (a *Adaptor) ResidencyMultiplier(m *meta.Meta) float64 {
	if m == nil || !IsClaudeModel(m.ActualModelName) {
		return 1
	}
	target := strings.TrimSpace(m.InferenceProfile)
	if target != "" && anthropic.IsClaude52(m.ActualModelName) {
		return 1
	}
	region := m.Config.Region
	if region == "" && a.AwsClient != nil {
		region = a.AwsClient.Options().Region
	}
	if target == "" {
		modelID, err := awsClaude.AwsModelID(m.ActualModelName)
		if err != nil {
			// Dispatch refuses a model without a Bedrock ID before any provider call.
			return 1
		}
		target = utils.CrossRegionProfile(modelID, region)
	}
	switch utils.TargetScope(target, region) {
	case utils.ScopeGlobal:
		return 1
	case utils.ScopeRegional:
		if !relaymodel.ClaudeVersionAtLeast(m.ActualModelName, 4, 5) {
			return 1
		}
		return claudeRegionalMultiplier
	default:
		return claudeGovCloudMultiplier
	}
}
