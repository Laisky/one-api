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

// SpeechAdaptor is the Azure-local catalog and pricing view of the Azure
// Speech protocol on an Azure channel. It is not registered as a channel or API
// type and never describes a whole channel: the audio relay, readiness and
// model display select it per request or per model, only when
// RoutesToSpeech holds. It inherits no Azure OpenAI models or prices.
type SpeechAdaptor struct{ openai.Adaptor }

// GetRequestURL returns the synthesis URL only for speech mode, from the
// channel's explicit azure_speech_endpoint (never from the primary BaseURL).
func (*SpeechAdaptor) GetRequestURL(m *meta.Meta) (string, error) {
	if m == nil || m.Mode != relaymode.AudioSpeech {
		return "", errors.New("Azure Speech only supports audio/speech")
	}
	return SpeechEndpoint(m.Config.AzureSpeechEndpoint)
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

// SpeechEndpoint returns the synthesis URL for an administrator-configured
// HTTPS Speech endpoint. Parameters: base is the stored azure_speech_endpoint.
// It rejects credentials, query strings, fragments and unrelated paths. A
// bare host is completed only for the two documented Azure forms, a resource
// custom domain (*.cognitiveservices.azure.com, /tts/cognitiveservices/v1) and
// a regional endpoint (<region>.tts.speech.microsoft.com,
// /cognitiveservices/v1). Any other host, such as a private or sovereign-cloud
// name, must spell out one of those two paths, so the gateway never guesses.
// Returns the full synthesis URL, or an error that fails the Speech route closed.
func SpeechEndpoint(base string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || strings.Contains(base, "#") {
		return "", errors.New("Azure Speech endpoint must be an HTTPS URL without credentials, query or fragment")
	}
	switch strings.TrimSuffix(u.Path, "/") {
	case "":
		// DNS names are case-insensitive; url.Hostname preserves the case.
		host := strings.ToLower(u.Hostname())
		switch {
		case strings.HasSuffix(host, ".cognitiveservices.azure.com"):
			u.Path = "/tts/cognitiveservices/v1"
		case strings.HasSuffix(host, ".tts.speech.microsoft.com"):
			u.Path = "/cognitiveservices/v1"
		default:
			return "", errors.New("Azure Speech endpoint on this host must include its synthesis path, /cognitiveservices/v1 or /tts/cognitiveservices/v1")
		}
	case "/cognitiveservices/v1", "/tts/cognitiveservices/v1":
		u.Path = strings.TrimSuffix(u.Path, "/")
	default:
		return "", errors.New("Azure Speech endpoint must use the documented synthesis path")
	}
	return u.String(), nil
}
