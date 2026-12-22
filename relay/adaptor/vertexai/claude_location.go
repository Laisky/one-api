package vertexai

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

const (
	// globalLocation routes to any region at the standard price.
	globalLocation = "global"
	// claudeRegionalMultiplier is Google's published factor of multi-region and
	// regional endpoints over the global price of Claude 4.5 and later models.
	// https://platform.claude.com/docs/en/about-claude/pricing#cloud-platform-pricing
	claudeRegionalMultiplier = 1.1
	// geminiRegionalMultiplier is the factor between the published non-global and
	// global prices of Gemini 3 and later models since July 1, 2026.
	// https://cloud.google.com/vertex-ai/generative-ai/pricing
	geminiRegionalMultiplier = 1.1
)

var _ adaptor.ResidencyPricer = (*Adaptor)(nil)

// nonEUEuropeanRegions lists the Google regions in Europe that the "eu"
// multi-region, which stays inside the European Union, does not cover.
var nonEUEuropeanRegions = []string{"europe-west2", "europe-west6"}

// vertexHost returns the Vertex AI host that serves location: the global
// endpoint, the "us" and "eu" multi-regions, or a single region.
// https://platform.claude.com/docs/en/build-with-claude/claude-models-on-google-cloud/google-managed#global-multi-region-and-regional-endpoints
func vertexHost(location string) string {
	switch location {
	case globalLocation:
		return "aiplatform.googleapis.com"
	case "us", "eu":
		return fmt.Sprintf("aiplatform.%s.rep.googleapis.com", location)
	default:
		return location + "-aiplatform.googleapis.com"
	}
}

// claudeLocation returns the location a Claude request is served from. Google
// serves models released after Claude Sonnet 4.6 on the global and multi-region
// endpoints only, so an unset region selects the global endpoint and a single
// region selects the multi-region that contains it, which keeps the data in the
// geography the operator chose at the same price. Parameters: name is the mapped
// model and region the channel's region. Returns: the location, or a channel
// capability refusal when no endpoint of the model lies in that geography.
func claudeLocation(name, region string) (string, error) {
	region = strings.ToLower(strings.TrimSpace(region))
	if !relaymodel.ClaudeVersionAtLeast(name, 4, 7) {
		if region == "" {
			return "us-central1", nil
		}
		return region, nil
	}
	switch {
	case region == "":
		return globalLocation, nil
	case region == globalLocation, region == "us", region == "eu":
		return region, nil
	case strings.HasPrefix(region, "us-"):
		return "us", nil
	case strings.HasPrefix(region, "europe-") && !slices.Contains(nonEUEuropeanRegions, region):
		return "eu", nil
	default:
		return "", adaptor.NewChannelCapabilityRefusal(errors.Errorf(
			"Vertex AI does not serve %s in region %s; set the channel region to global, us or eu", name, region))
	}
}

// ResidencyMultiplier implements adaptor.ResidencyPricer: the multi-region and regional
// endpoints cost more than the global one for Claude 4.5 and for Gemini 3 and later
// models. Parameters: m is the request metadata. Returns: 1 for the global endpoint,
// for models without that premium, for Live models, whose catalog states the price of
// their regional endpoints, and for models only an operator tariff prices, which
// already states the price of the channel's endpoint.
func (a *Adaptor) ResidencyMultiplier(m *meta.Meta) float64 {
	if m == nil || a.RequiresOperatorTariff(m.ActualModelName) {
		return 1
	}
	factor, location := 1.0, globalLocation
	switch getModelEndpointType(m.ActualModelName) {
	case EndpointTypeClaude:
		if !relaymodel.ClaudeVersionAtLeast(m.ActualModelName, 4, 5) {
			return 1
		}
		factor = claudeRegionalMultiplier
		var err error
		if location, err = claudeLocation(m.ActualModelName, m.Config.Region); err != nil {
			location = ""
		}
	case EndpointTypeGemini:
		if !geminiOpenaiCompatible.GeminiVersionAtLeast(m.ActualModelName, 3) || adaptor.IsLiveOnlyGoogleModel(m.ActualModelName) {
			return 1
		}
		factor = geminiRegionalMultiplier
		_, location = a.getDefaultHostAndLocation(m)
	}
	if configured := endpointLocation(m.UpstreamEndpointURLOverride()); configured != "" {
		location = configured
	}
	if location == globalLocation {
		return 1
	}
	return factor
}

// endpointLocation returns the location that a Vertex AI URL names in its resource
// path. Parameter endpoint is an operator's endpoint, which may be empty. Returns: the
// lower-case location, or "" when the URL names none, as the one of a private proxy.
func endpointLocation(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	segments := strings.Split(parsed.Path, "/")
	index := slices.Index(segments, "locations")
	if index < 0 || index+1 >= len(segments) {
		return ""
	}
	return strings.ToLower(segments[index+1])
}
