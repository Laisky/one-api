package relaymode

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGetByPathRealtimeTranslation checks that the translation paths are never relayed
// as an ordinary Realtime session, and that neighbouring paths keep their mode.
func TestGetByPathRealtimeTranslation(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/v1/realtime/translations", "/v1/realtime/translations/calls", "/v1/realtime/translations/client_secrets"} {
		require.Equal(t, RealtimeTranslation, GetByPath(path), "path %q", path)
	}
	for _, path := range []string{"/v1/realtime", "/v1/realtime/sessions", "/v1/realtime/translationsx"} {
		require.Equal(t, Realtime, GetByPath(path), "path %q", path)
	}
	require.Equal(t, "realtime_translation", String(RealtimeTranslation))
	require.Greater(t, RealtimeTranslation, Decisions, "the mode must be appended so existing mode values do not shift")
}
