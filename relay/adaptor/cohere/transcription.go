package cohere

import (
	"strings"

	"github.com/Laisky/one-api/relay/adaptor"
)

// TranscriptionURL returns Cohere's documented native audio route, preserving
// a custom base or explicit endpoint override. Only the bundled legacy global
// base is normalized to the currently documented global API hostname.
func TranscriptionURL(base, override string) string {
	if override != "" {
		return override
	}
	base = adaptor.NormalizeBaseURL(base)
	switch base {
	case "", "https://api.cohere.ai", "https://api.cohere.ai/v2":
		base = "https://api.cohere.com"
	}
	return strings.TrimSuffix(base, "/v2") + "/v2/audio/transcriptions"
}

// IsTranscriptionModel identifies the documented native audio-only model IDs.
func IsTranscriptionModel(name string) bool {
	switch name {
	case "cohere-transcribe-03-2026", "cohere-transcribe-2.0", "cohere-transcribe-2.0-nano", "cohere-transcribe-arabic-07-2026":
		return true
	default:
		return false
	}
}
