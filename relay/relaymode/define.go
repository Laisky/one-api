package relaymode

const (
	Unknown = iota
	ChatCompletions
	Completions
	Embeddings
	Moderations
	ImagesGenerations
	Edits
	AudioSpeech
	AudioTranscription
	AudioTranslation
	// Proxy is a special relay mode for proxying requests to custom upstream
	Proxy
	Rerank
	ImagesEdits
	// ResponseAPI is for OpenAI Response API direct requests
	ResponseAPI
	// ClaudeMessages is for Claude Messages API direct requests
	ClaudeMessages
	// Realtime is for OpenAI Realtime API websocket sessions
	Realtime
	// Videos handles OpenAI video generation endpoints (e.g., /v1/videos)
	Videos
	// OCR handles document OCR / layout parsing endpoints (e.g., /v1/layout_parsing)
	OCR
	// VoiceClone handles voice cloning / timbre replication endpoints
	// (e.g., /v1/voice/clones, Zhipu /api/paas/v4/voice/clone).
	VoiceClone
	// SystemOne handles TypeSafe's native typed evaluation API.
	SystemOne
	// AsyncVideos is the provider-independent durable submit/poll API.
	AsyncVideos
	// MuAsyncVideos is MuAPI's native submit/poll capability, not legacy Videos.
	MuAsyncVideos
	// Live is for GPT-Live sessions over /v1/live (the WebSocket transport at
	// GET /v1/live/sessions, whose model arrives in the first session.start frame).
	Live
	// Decisions is for OpenAI's standalone Decisions API (POST /v1/decisions).
	Decisions
	// RealtimeTranslation is for OpenAI Realtime translation sessions over WebSocket
	// (GET /v1/realtime/translations), which are billed by audio duration.
	RealtimeTranslation
)

// String returns the stable snake_case name of a relay mode, used for logs,
// metrics labels and billing traces. Parameters: mode is a relay mode constant.
// Returns: the mode name, or "unknown" for an unrecognized mode.
func String(mode int) string {
	switch mode {
	case ChatCompletions:
		return "chat"
	case Completions:
		return "completion"
	case Embeddings:
		return "embedding"
	case Moderations:
		return "moderation"
	case ImagesGenerations:
		return "image_generation"
	case Edits:
		return "edit"
	case AudioSpeech:
		return "audio_speech"
	case AudioTranscription:
		return "audio_transcription"
	case AudioTranslation:
		return "audio_translation"
	case Proxy:
		return "proxy"
	case Rerank:
		return "rerank"
	case ImagesEdits:
		return "image_edit"
	case ResponseAPI:
		return "response_api"
	case ClaudeMessages:
		return "claude_messages"
	case Realtime:
		return "realtime"
	case Videos:
		return "video"
	case OCR:
		return "ocr"
	case VoiceClone:
		return "voice_clone"
	case SystemOne:
		return "systemone"
	case AsyncVideos:
		return "async_videos"
	case MuAsyncVideos:
		return "mu_async_videos"
	case Live:
		return "live"
	case Decisions:
		return "decisions"
	case RealtimeTranslation:
		return "realtime_translation"
	default:
		return "unknown"
	}
}
