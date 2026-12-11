package azure

import (
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	SpeechOpenAIVoices   = "azure-speech-openai"
	SpeechOpenAIHDVoices = "azure-speech-openai-hd"
)

// SpeechAdaptor is the Azure-local catalog and pricing view of an Azure channel
// instance configured with azure_service "speech". It is not registered as a
// channel or API type: PricingAdaptorForService returns it for instance-aware
// pricing, readiness and model display, and the audio relay owns dispatch and
// settlement. It inherits no Azure OpenAI models or prices.
type SpeechAdaptor struct{ openai.Adaptor }

// GetRequestURL returns the synthesis URL only for speech mode.
func (*SpeechAdaptor) GetRequestURL(m *meta.Meta) (string, error) {
	if m == nil || m.Mode != relaymode.AudioSpeech {
		return "", errors.New("Azure Speech only supports audio/speech")
	}
	return SpeechEndpoint(m.BaseURL)
}

// GetModelList returns the two explicit pricing tiers for legacy OpenAI voices.
func (*SpeechAdaptor) GetModelList() []string {
	return []string{SpeechOpenAIVoices, SpeechOpenAIHDVoices}
}

// GetChannelName returns the Azure channel name, because Speech is a service
// variant of the existing Azure channel rather than another provider.
func (*SpeechAdaptor) GetChannelName() string { return "azure" }

// GetDefaultModelPricing returns no default rates because they vary with region,
// tier and resource agreement. Set an explicit character tariff on the channel.
func (*SpeechAdaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig { return nil }

// GetGlobalFallbackModelPricing does not publish Speech rates globally.
func (*SpeechAdaptor) GetGlobalFallbackModelPricing() map[string]adaptor.ModelConfig { return nil }

// RequiresOperatorTariff requires channel-owned rates, not prices from another
// provider or the global model catalog.
func (*SpeechAdaptor) RequiresOperatorTariff(_ string) bool { return true }

// SpeechEndpoint returns the synthesis path for an administrator-configured HTTPS
// Speech endpoint. It rejects credentials, query strings, fragments and unrelated paths.
func SpeechEndpoint(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || strings.Contains(base, "#") {
		return "", errors.New("Azure Speech endpoint must be an HTTPS URL without credentials, query or fragment")
	}
	switch strings.TrimSuffix(u.Path, "/") {
	case "":
		// DNS names are case-insensitive; url.Hostname preserves the case.
		if strings.HasSuffix(strings.ToLower(u.Hostname()), ".cognitiveservices.azure.com") {
			u.Path = "/tts/cognitiveservices/v1"
		} else {
			u.Path = "/cognitiveservices/v1"
		}
	case "/cognitiveservices/v1", "/tts/cognitiveservices/v1":
		u.Path = strings.TrimSuffix(u.Path, "/")
	default:
		return "", errors.New("Azure Speech endpoint must use the documented synthesis path")
	}
	return u.String(), nil
}
