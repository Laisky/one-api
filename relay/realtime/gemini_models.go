package realtime

// geminiLiveModels are the conversational models that share the Developer API prices of
// Gemini 3.8 Live. Source, read 2026-12-22: https://aistudio.google.com/docs/pricing.
var geminiLiveModels = map[string]struct{}{
	"gemini-3.8-live":                   {},
	"gemini-3.8-live-extended-thinking": {},
	"gemini-4-live":                     {},
	"gemini-live-1":                     {},
}

// IsGeminiLiveModel identifies the researched conversational models with bundled
// Developer API prices. Parameters: model is the mapped upstream ID. Returns: true for
// those exact IDs. This is not a Live admission allowlist: other administrator-configured
// native models use explicit pricing.
func IsGeminiLiveModel(model string) bool {
	_, ok := geminiLiveModels[model]
	return ok
}

// audioResponseOnlyModels lists the native Live models whose only response
// modality is AUDIO (text arrives as an output transcription). Sources, read
// 2026-12-09: https://ai.google.dev/gemini-api/docs/live ("The native audio
// models only support AUDIO response modality"), the gemini-3.8-live and
// gemini-3.1-flash-live-preview model pages ("Audio is the only supported
// response modality") and https://cloud.google.com/vertex-ai/generative-ai/docs/live-api
// (conversational Live models output audio; Live Translate is audio-to-audio). For the
// models since Gemini 4, read 2026-12-22: https://aistudio.google.com/docs/live-api/capabilities.
var audioResponseOnlyModels = map[string]struct{}{
	"gemini-3.8-live":                    {},
	"gemini-3.8-live-extended-thinking":  {},
	"gemini-3.1-flash-live-preview":      {},
	"gemini-3.5-live-translate-preview":  {},
	"gemini-live-2.5-flash-native-audio": {},
	"gemini-live-1":                      {},
	"gemini-4-live":                      {},
	"gemini-4-live-translate":            {},
}

// transcribingModels lists the Live models that only turn speech into text. Source, read
// 2026-12-22: https://aistudio.google.com/docs/live-api/live-transcribe
// (response_modalities=["TEXT"]).
var transcribingModels = map[string]struct{}{
	"gemini-3.5-transcribe-live":         {},
	"gemini-3.5-transcribe-live-preview": {},
	"gemini-transcribe-live-1":           {},
}

// TranscribesOnly reports whether a Live model answers with the text of the caller's speech,
// which it sends as inputTranscription. Parameters: model is the mapped upstream ID.
// Returns: true for the listed IDs, whose response modality is TEXT.
func TranscribesOnly(model string) bool {
	_, ok := transcribingModels[model]
	return ok
}

// RequiresAudioResponse reports whether a Live model answers only in AUDIO.
// Parameters: model is the mapped upstream ID. Returns: true for the listed
// IDs, whose setup is pinned to AUDIO and whose tariff must therefore price
// audio output before a session is admitted; false for other (possibly
// administrator-configured) models, which may also answer in TEXT.
func RequiresAudioResponse(model string) bool {
	_, ok := audioResponseOnlyModels[model]
	return ok
}
