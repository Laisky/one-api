package azure

import (
	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	// ServiceFoundry is the default Azure protocol: Azure OpenAI deployments and
	// Foundry Claude models. It is selected by an absent or empty azure_service.
	ServiceFoundry = ""
	// ServiceSpeech selects Azure Speech text-to-speech for one Azure channel
	// instance. Such an instance serves only POST /v1/audio/speech.
	ServiceSpeech = "speech"
)

// ErrUnknownService marks an azure_service value this build does not support.
// Unknown values are refused instead of falling back to another protocol.
var ErrUnknownService = errors.New("unknown Azure service")

// ResolveService validates the per-channel azure_service setting. Parameters:
// raw is the stored config value. Returns ServiceFoundry for an empty value,
// ServiceSpeech for "speech", and ErrUnknownService for anything else. The
// value is compared exactly so a typo cannot silently select legacy behavior.
func ResolveService(raw string) (string, error) {
	switch raw {
	case ServiceFoundry, ServiceSpeech:
		return raw, nil
	default:
		return "", errors.Wrapf(ErrUnknownService, "azure_service %q (supported: empty for Azure OpenAI/Foundry, %q)", raw, ServiceSpeech)
	}
}

// ChannelService returns the resolved Azure service of one channel instance.
// Parameters: channelType is the persisted channel type and raw its stored
// azure_service value. Returns ServiceFoundry for every non-Azure channel (the
// setting is ignored there), or the result of ResolveService for Azure.
func ChannelService(channelType int, raw string) (string, error) {
	if channelType != channeltype.Azure {
		return ServiceFoundry, nil
	}
	return ResolveService(raw)
}

// IsSpeechModel reports whether name is one of the explicit Azure Speech
// targets that an operator maps compatible aliases to. Parameters: name is an
// upstream (mapped) model ID. Returns true for the standard and HD targets.
func IsSpeechModel(name string) bool {
	return name == SpeechOpenAIVoices || name == SpeechOpenAIHDVoices
}

// PricingAdaptorForService returns the Azure-local pricing and catalog view for
// an instance-specific service. Parameters: service is a resolved Azure service.
// Returns a Speech catalog for ServiceSpeech, or nil when the type-level Azure
// adaptor already describes the instance. It never registers a public type.
func PricingAdaptorForService(service string) adaptor.Adaptor {
	if service == ServiceSpeech {
		return &SpeechAdaptor{}
	}
	return nil
}
