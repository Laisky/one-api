package relaymode

import "strings"

// GetByPath resolves the relay mode for a request path. Parameters: path is the
// request URL path. Returns: the matching relay mode constant, or Unknown.
func GetByPath(path string) int {
	switch {
	case path == "/v1/systemone":
		return SystemOne
	case path == "/v1/decisions":
		return Decisions
	case path == "/v1/realtime/translations", strings.HasPrefix(path, "/v1/realtime/translations/"):
		return RealtimeTranslation
	case strings.HasPrefix(path, "/v1/realtime"):
		return Realtime
	case path == "/v1/live", strings.HasPrefix(path, "/v1/live/"):
		return Live
	case strings.HasPrefix(path, "/v1/oneapi/proxy"):
		return Proxy
	case strings.HasPrefix(path, "/v1/responses"):
		return ResponseAPI
	case strings.HasPrefix(path, "/v1/messages"):
		return ClaudeMessages
	case strings.HasPrefix(path, "/v1/chat/completions"):
		return ChatCompletions
	case strings.HasPrefix(path, "/v1/completions"):
		return Completions
	case strings.HasPrefix(path, "/v1/embeddings"),
		strings.HasSuffix(path, "embeddings"):
		return Embeddings
	case strings.HasPrefix(path, "/v1/rerank"),
		strings.HasSuffix(path, "/v2/rerank"),
		strings.HasSuffix(path, "/rerank"),
		strings.HasSuffix(path, "/rerankers"):
		return Rerank
	case strings.HasPrefix(path, "/v1/moderations"):
		return Moderations
	case strings.HasPrefix(path, "/v1/images/generations"):
		return ImagesGenerations
	case strings.HasPrefix(path, "/v1/edits"):
		return Edits
	case strings.HasPrefix(path, "/v1/audio/speech"):
		return AudioSpeech
	case strings.HasPrefix(path, "/v1/audio/transcriptions"):
		return AudioTranscription
	case strings.HasPrefix(path, "/v1/audio/translations"):
		return AudioTranslation
	case strings.HasPrefix(path, "/v1/images/edits"):
		return ImagesEdits
	case path == "/v1/async/videos", strings.HasPrefix(path, "/v1/async/videos/"):
		return AsyncVideos
	case strings.HasPrefix(path, "/v1/videos"):
		return Videos
	case strings.HasPrefix(path, "/v1/voice/clones"),
		strings.HasPrefix(path, "/v1/voice/clone"),
		strings.HasSuffix(path, "/voice/clone"),
		strings.HasSuffix(path, "/voice_clone"):
		return VoiceClone
	case strings.HasPrefix(path, "/api/paas/v4/layout_parsing"):
		return OCR
	default:
		return Unknown
	}
}
