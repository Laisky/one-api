package gemini

import (
	"io"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// TestLiveLifetimeOutlivesGoogles keeps the gateway from cutting a session that Google
// still serves: its longest documented connection lasts about 60 minutes.
func TestLiveLifetimeOutlivesGoogles(t *testing.T) {
	require.Greater(t, defaultLivePumpOptions().lifetime, 2*time.Hour)
}

// TestLiveSetupRejectionCarriesTheCloseCode tells a setup that can never work from a
// provider that is busy, and does not repeat the provider's text.
func TestLiveSetupRejectionCarriesTheCloseCode(t *testing.T) {
	for _, tc := range []struct {
		err    error
		code   int
		reason string
	}{
		{&websocket.CloseError{Code: 1007, Text: "projects/secret"}, 1008, "gemini_live_setup_rejected: provider close code 1007"},
		{&websocket.CloseError{Code: 1008, Text: "projects/secret"}, 1008, "gemini_live_setup_rejected: provider close code 1008"},
		{&websocket.CloseError{Code: 1011, Text: "quota"}, 1013, "gemini_live_setup_rejected: provider close code 1011"},
		{&websocket.CloseError{Code: 1006}, 1013, "gemini_live_setup_rejected"},
		{io.ErrUnexpectedEOF, 1013, "gemini_live_setup_rejected"},
	} {
		code, reason := liveSetupRejection(tc.err)
		require.Equal(t, tc.code, code)
		require.Equal(t, tc.reason, reason)
	}
}

// TestLiveToolCoverageAfterRedeclaration trusts only a function that both declarations
// make the provider wait for.
func TestLiveToolCoverageAfterRedeclaration(t *testing.T) {
	coverage := newLiveToolCoverage(map[string]bool{"kept": true, "relaxed": true})
	coverage.redeclare(map[string]bool{"kept": true, "tightened": true})
	require.Equal(t, map[string]bool{"kept": true}, coverage.blocking)
}

// TestLiveHandleContext carries the size of a conversation into its handle and from the
// handle into the funding of the first turn. Generated video is not read again.
func TestLiveHandleContext(t *testing.T) {
	gate := newTestLiveGate(-1)
	spend, err := newLiveSpend(gate, []byte(`{"setup":{"generationConfig":{"maxOutputTokens":100}}}`), nil)
	require.NoError(t, err)
	spend.continueFrom(&liveHandle{Context: 40_000})
	require.GreaterOrEqual(t, spend.conversation(), int64(40_000))
	require.NoError(t, spend.admit(realtime.Estimate{Text: 10}))
	funded := gate.ensured[len(gate.ensured)-1]
	require.GreaterOrEqual(t, funded.InputTokens(), int64(40_010))
	require.EqualValues(t, 15, liveContextTokens(realtime.Estimate{Text: 10, OutputAudio: 5, OutputVideo: 6192}))
}
