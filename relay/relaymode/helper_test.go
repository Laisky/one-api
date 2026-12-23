package relaymode

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetByPathRealtime(t *testing.T) {
	t.Parallel()
	require.Equal(t, Realtime, GetByPath("/v1/realtime"), "expected Realtime")
	require.Equal(t, Realtime, GetByPath("/v1/realtime?model=gpt-4o-realtime-preview"), "expected Realtime with query")
}

func TestGetByPathVideos(t *testing.T) {
	t.Parallel()
	require.Equal(t, Videos, GetByPath("/v1/videos"), "expected Videos")
	require.Equal(t, Videos, GetByPath("/v1/videos/video_123"), "expected Videos with path segment")
}

func TestGetByPathOCR(t *testing.T) {
	t.Parallel()
	require.Equal(t, OCR, GetByPath("/api/paas/v4/layout_parsing"), "expected OCR for /api/paas/v4/layout_parsing")
	require.Equal(t, OCR, GetByPath("/api/paas/v4/layout_parsing?model=glm-ocr"), "expected OCR with query params")
}

func TestGetByPathOCR_NotMatched(t *testing.T) {
	t.Parallel()
	// Paths that should NOT match OCR
	require.Equal(t, Unknown, GetByPath("/v1/layout_parsing"), "v1 prefix should not match OCR")
	require.Equal(t, Unknown, GetByPath("/api/paas/v3/layout_parsing"), "v3 should not match OCR")
	require.Equal(t, Unknown, GetByPath("/layout_parsing"), "bare path should not match OCR")
}

func TestOCRModeString(t *testing.T) {
	t.Parallel()
	require.Equal(t, "ocr", String(OCR))
}

// TestGetByPathVoiceClone verifies voice-clone path detection across the
// client-facing and Zhipu-compatible surfaces.
func TestGetByPathVoiceClone(t *testing.T) {
	t.Parallel()

	require.Equal(t, VoiceClone, GetByPath("/v1/voice/clones"), "expected VoiceClone for /v1/voice/clones")
	require.Equal(t, VoiceClone, GetByPath("/v1/voice/clone"), "expected VoiceClone for /v1/voice/clone")
	require.Equal(t, VoiceClone, GetByPath("/api/paas/v4/voice/clone"), "expected VoiceClone for /api/paas/v4/voice/clone")
	require.Equal(t, VoiceClone, GetByPath("/api/paas/v4/voice_clone"), "expected VoiceClone for /api/paas/v4/voice_clone")
	require.Equal(t, "voice_clone", String(VoiceClone), "expected voice_clone mode string")
}

// TestGetByPathLive verifies that every GPT-Live path resolves to the Live
// relay mode while look-alike prefixes do not. Parameters: t is the test handle.
func TestGetByPathLive(t *testing.T) {
	t.Parallel()

	require.Equal(t, Live, GetByPath("/v1/live"), "expected Live for the bare prefix")
	require.Equal(t, Live, GetByPath("/v1/live/sessions"), "expected Live for the WebSocket transport")
	require.Equal(t, Live, GetByPath("/v1/live/sessions/sess_123/accept"), "expected Live for session control paths")
	require.Equal(t, Live, GetByPath("/v1/live/connections"), "expected Live for connection paths")
	require.Equal(t, Unknown, GetByPath("/v1/livestream"), "look-alike prefix must not resolve to Live")
	require.Equal(t, Realtime, GetByPath("/v1/realtime"), "Realtime mapping must stay unchanged")
	require.Equal(t, "live", String(Live), "expected live mode string")
	require.Greater(t, Live, MuAsyncVideos, "Live must be appended so existing mode values do not shift")
}
