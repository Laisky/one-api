package realtime

// IsGeminiLiveModel identifies the researched 3.8 family with bundled Developer
// API prices and model-specific setup rules. Parameters: model is the mapped
// upstream ID. Returns: true for those exact IDs. This is not a Live admission
// allowlist: other administrator-configured native models use explicit pricing.
func IsGeminiLiveModel(model string) bool {
	return model == "gemini-3.8-live" || model == "gemini-3.8-live-extended-thinking"
}

// audioResponseOnlyModels lists the native Live models whose only response
// modality is AUDIO (text arrives as an output transcription). Sources, read
// 2026-12-09: https://ai.google.dev/gemini-api/docs/live ("The native audio
// models only support AUDIO response modality"), the gemini-3.8-live and
// gemini-3.1-flash-live-preview model pages ("Audio is the only supported
// response modality") and https://cloud.google.com/vertex-ai/generative-ai/docs/live-api
// (conversational Live models output audio; Live Translate is audio-to-audio).
var audioResponseOnlyModels = map[string]struct{}{
	"gemini-3.8-live":                    {},
	"gemini-3.8-live-extended-thinking":  {},
	"gemini-3.1-flash-live-preview":      {},
	"gemini-3.5-live-translate-preview":  {},
	"gemini-live-2.5-flash-native-audio": {},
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
