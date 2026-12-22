package tts

import (
	"slices"

	"github.com/Laisky/errors/v2"
)

// Provider is the Google API that serves a speech request.
type Provider int

const (
	// GeminiAPI is the Gemini Developer API.
	GeminiAPI Provider = iota
	// VertexAI is Google Cloud, whose TTS models take other request fields.
	VertexAI
)

// speechModel describes how one text-to-speech model takes its request.
type speechModel struct {
	id string
	// speechMetadata marks the protocol since Gemini 3.8: the transcript is spoken
	// verbatim, and style and speaker are separate fields. Older models read both from
	// the text.
	speechMetadata bool
	// unaryOnGeminiAPI marks a model that streams on Vertex AI only.
	// https://ai.google.dev/gemini-api/docs/speech-generation
	unaryOnGeminiAPI bool
	// singleSpeaker marks a model without dialogue.
	singleSpeaker bool
}

// speechModels lists the supported models. The names of the Gemini 2.5 models differ
// between the two APIs.
//
// Sources, read 2026-12-22:
//   - https://ai.google.dev/gemini-api/docs/speech-generation
//   - https://docs.cloud.google.com/text-to-speech/docs/gemini-tts
//   - https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/text-to-speech/overview
var speechModels = []speechModel{
	{id: "gemini-3.8-flash-tts", speechMetadata: true},
	{id: "gemini-3.8-flash-lite-tts", speechMetadata: true},
	{id: "gemini-3.1-flash-tts-preview"},
	{id: "gemini-2.5-flash-tts"},
	{id: "gemini-2.5-pro-tts"},
	{id: "gemini-2.5-flash-lite-preview-tts", singleSpeaker: true},
	{id: "gemini-2.5-flash-preview-tts", unaryOnGeminiAPI: true},
	{id: "gemini-2.5-pro-preview-tts", unaryOnGeminiAPI: true},
}

// findModel returns the description of a supported model. Parameter model is a client
// or mapped name. Returns: a constant entry and whether the model is supported.
func findModel(model string) (speechModel, bool) {
	index := slices.IndexFunc(speechModels, func(entry speechModel) bool { return entry.id == model })
	if index < 0 {
		return speechModel{}, false
	}
	return speechModels[index], true
}

// ModelIDs returns the upstream names of all supported models in a new slice.
func ModelIDs() []string {
	names := make([]string, 0, len(speechModels))
	for _, entry := range speechModels {
		names = append(names, entry.id)
	}
	return names
}

// CanonicalModelID returns a constant upstream identifier for a supported client model.
// Untrusted model text is never returned for interpolation into a network request URL.
func CanonicalModelID(model string) string {
	entry, _ := findModel(model)
	return entry.id
}

// SupportsModel reports whether model speaks a protocol that this package implements.
func SupportsModel(model string) bool {
	_, ok := findModel(model)
	return ok
}

// outputLimit checks the output token limit of a caller. Parameters: requested is the
// caller's value, 0 for none, and provider the API that serves the request. Returns:
// the most tokens that the answer can have, and an error for a limit out of range or
// one that the provider refuses.
func outputLimit(requested int, provider Provider) (int, error) {
	if requested == 0 {
		return MaxOutputTokens, nil
	}
	if requested < 0 || requested > MaxOutputTokens {
		return 0, errors.New("invalid Gemini speech output token limit")
	}
	if provider == VertexAI {
		return 0, errors.New("Vertex AI accepts no output token limit for speech; omit gemini.max_output_tokens")
	}
	return requested, nil
}
