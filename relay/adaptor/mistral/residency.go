package mistral

import (
	"net/url"
	"strings"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// regionalInferenceMultiplier is what Mistral charges on a regional host over the list
// price of tokens, cache, pages, recordings and characters alike.
const regionalInferenceMultiplier = 1.1

// The Mistral adaptor prices regional inference for every quota computation.
var _ adaptor.ResidencyPricer = (*Adaptor)(nil)

// regionalHosts lists Mistral's regional hosts, verified 2026-12-22:
// https://docs.mistral.ai/inference/regional-inference
// https://docs.mistral.ai/inference/pricing
var regionalHosts = map[string]bool{"api.eu.mistral.ai": true, "api.us.mistral.ai": true}

// ResidencyMultiplier returns the factor Mistral applies to every price for the host
// that m is sent to. It implements adaptor.ResidencyPricer. Parameters: m is the request
// metadata. Returns: the regional surcharge on a regional host, otherwise 1.
func (a *Adaptor) ResidencyMultiplier(m *meta.Meta) float64 {
	if m == nil || m.ChannelType != channeltype.Mistral {
		return 1
	}
	endpoint := m.UpstreamEndpointURLOverride()
	if endpoint == "" {
		endpoint = m.BaseURL
	}
	target, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || !regionalHosts[strings.TrimSuffix(strings.ToLower(target.Hostname()), ".")] {
		return 1
	}
	return regionalInferenceMultiplier
}
