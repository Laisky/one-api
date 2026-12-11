package azure

import (
	"strings"

	"github.com/Laisky/one-api/relay/channeltype"
)

// IsSpeechModel reports whether name is one of the explicit Azure Speech
// targets that an operator maps compatible aliases to. Parameters: name is an
// upstream (mapped) model ID. Returns true for the standard and HD targets.
func IsSpeechModel(name string) bool {
	return name == SpeechOpenAIVoices || name == SpeechOpenAIHDVoices
}

// SpeechEnabled reports whether an Azure channel has opted in to Azure Speech.
// Parameters: channelType is the persisted channel type and speechEndpoint the
// stored azure_speech_endpoint. Returns true only for an Azure channel with a
// nonblank endpoint; every existing row (no endpoint) returns false.
func SpeechEnabled(channelType int, speechEndpoint string) bool {
	return channelType == channeltype.Azure && strings.TrimSpace(speechEndpoint) != ""
}

// RoutesToSpeech reports whether one request uses the Azure Speech protocol.
// The protocol is chosen per request after model mapping, never per channel:
// the channel must have opted in with an explicit Speech endpoint and the
// mapped target must be an explicit Speech target. A legacy deployment that
// happens to be named like a Speech target keeps its original protocol on a
// channel without a Speech endpoint. Parameters: channelType and
// speechEndpoint describe the channel; upstreamModel is the mapped model.
// Returns true when the request must use Azure Speech.
func RoutesToSpeech(channelType int, speechEndpoint, upstreamModel string) bool {
	return SpeechEnabled(channelType, speechEndpoint) && IsSpeechModel(upstreamModel)
}

// SpeechOnly reports whether every configured model of a channel routes to
// Azure Speech, as with a standalone Speech resource. Such a channel serves no
// chat, so it is not a chat-probe target and has no Foundry reset defaults.
// Parameters: channelType and speechEndpoint describe the channel, models are
// its supported model names and mapping its model mapping. Returns false for
// an empty model list or any model served by another protocol.
func SpeechOnly(channelType int, speechEndpoint string, models []string, mapping map[string]string) bool {
	if !SpeechEnabled(channelType, speechEndpoint) || len(models) == 0 {
		return false
	}
	for _, name := range models {
		if !IsSpeechModel(MappedModelName(name, mapping)) {
			return false
		}
	}
	return true
}

// MappedModelName returns the upstream model a request for name reaches, with
// exactly the relay's mapping rule (meta.GetMappedModelName): a nonempty
// mapped value wins verbatim, otherwise the name itself. It never trims, so a
// mapping that dispatch would not treat as a Speech target is not classified
// as one here either. Parameters: name is the requested model and mapping the
// channel's model mapping (nil allowed). Returns the upstream model name.
func MappedModelName(name string, mapping map[string]string) string {
	if mapped := mapping[name]; mapped != "" {
		return mapped
	}
	return name
}
