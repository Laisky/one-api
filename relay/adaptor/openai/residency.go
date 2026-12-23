package openai

import (
	"net/url"
	"strings"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// regionalProcessingMultiplier is OpenAI's surcharge for requests sent to a
// data-residency host. The documentation states it per endpoint and model and names
// no price it leaves out, so it covers tokens, images, audio, session time and
// hosted tools alike.
const regionalProcessingMultiplier = 1.1

// The OpenAI adaptor prices regional processing for every quota computation.
var _ adaptor.ResidencyPricer = (*Adaptor)(nil)

// regionalHosts lists OpenAI's data-residency hosts, verified 2026-12-22:
// https://developers.openai.com/api/docs/guides/your-data.md
var regionalHosts = map[string]bool{
	"us.api.openai.com": true, "eu.api.openai.com": true, "au.api.openai.com": true, "ca.api.openai.com": true,
	"jp.api.openai.com": true, "in.api.openai.com": true, "sg.api.openai.com": true, "kr.api.openai.com": true,
	"gb.api.openai.com": true, "ae.api.openai.com": true,
}

// regionalSurchargeExemptPrefixes names the models released before 2026-03-05, to
// which the surcharge does not apply. A prefix matches the name itself and its
// dash-separated variants; every other model pays the surcharge, so a missing name
// can never be under-billed. A family whose later generations could extend its name
// with a dash is therefore listed by generation.
var regionalSurchargeExemptPrefixes = []string{
	"gpt-3.5", "gpt-4", "gpt-4o", "gpt-4.1", "gpt-4.5", "chatgpt-4o",
	"gpt-5", "gpt-5.1", "gpt-5.2", "gpt-5.3",
	"o1", "o3", "o4", "codex-mini", "computer-use-preview", "gpt-oss-20b", "gpt-oss-120b",
	"text-embedding-ada", "text-embedding-3", "text-moderation", "omni-moderation-latest", "omni-moderation-2024",
	"whisper-1", "tts-1", "dall-e-2", "dall-e-3", "sora-2",
	"gpt-image-1", "gpt-image-1.5", "gpt-audio-2025", "gpt-audio-mini", "gpt-audio-1.5", "babbage-002", "davinci-002",
	"gpt-realtime-2025", "gpt-realtime-mini", "gpt-realtime-1.5",
}

// ResidencyMultiplier returns the factor OpenAI applies to every price for the host
// that m is sent to. It implements adaptor.ResidencyPricer. Parameters:
// m is the request metadata. Returns: the regional surcharge for a model subject
// to it on a data-residency host, otherwise 1.
func (a *Adaptor) ResidencyMultiplier(m *meta.Meta) float64 {
	if m == nil || m.ChannelType != channeltype.OpenAI {
		return 1
	}
	endpoint := m.UpstreamEndpointURLOverride()
	if endpoint == "" {
		endpoint = m.BaseURL
	}
	target, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || !regionalHosts[strings.TrimSuffix(strings.ToLower(target.Hostname()), ".")] ||
		regionalSurchargeExempt(m.ActualModelName) {
		return 1
	}
	return regionalProcessingMultiplier
}

// regionalSurchargeExempt reports whether modelName belongs to a family released
// before the surcharge took effect. Parameters: modelName is the mapped model ID;
// a fine-tuned model follows its base model.
func regionalSurchargeExempt(modelName string) bool {
	name := strings.TrimPrefix(normalizedModelName(modelName), "ft:")
	if name == "gpt-realtime" || name == "gpt-audio" {
		// Later generations extend these names with a dash.
		return true
	}
	for _, family := range regionalSurchargeExemptPrefixes {
		if rest, ok := strings.CutPrefix(name, family); ok && (rest == "" || rest[0] == '-' || rest[0] == ':') {
			return true
		}
	}
	return false
}
