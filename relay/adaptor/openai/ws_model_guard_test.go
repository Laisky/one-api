package openai

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireGuardedFrame checks what a model guard does with one client frame. Parameters:
// guard is the guard under test and in the frame; model is the name the forwarded frame
// must carry, empty when it must pass byte for byte; denied is true for a frame whose
// model the handshake did not authorize. A denied frame comes back unchanged and is not
// forwarded: the caller sends an error event and closes the connection.
func requireGuardedFrame(t *testing.T, guard func([]byte) ([]byte, error), in, model string, denied bool) {
	t.Helper()
	out, err := guard([]byte(in))
	if denied {
		require.ErrorIs(t, err, ErrModelSwitchDenied)
	} else {
		require.NoError(t, err)
	}
	if model == "" {
		require.Equal(t, in, string(out))
		return
	}
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	require.Equal(t, model, parsed["model"])
}

// TestEnforceResponseCreateModel checks that a client cannot switch to another, more
// expensive model once the handshake has pinned one, and that every other frame passes.
func TestEnforceResponseCreateModel(t *testing.T) {
	t.Parallel()
	const bound = "gpt-4o-mini"
	for name, tc := range map[string]struct {
		frame, origin, actual string
		model                 string
		denied                bool
	}{
		"another event":       {frame: `{"type":"response.output_text.delta","delta":"hi"}`, origin: bound, actual: bound},
		"missing model":       {frame: `{"type":"response.create","input":[]}`, actual: bound, model: bound},
		"empty model":         {frame: `{"type":"response.create","model":"","input":[]}`, actual: bound, model: bound},
		"bound model":         {frame: `{"type":"response.create","model":"gpt-4o-mini","input":[]}`, origin: bound, actual: bound},
		"mapped channel name": {frame: `{"type":"response.create","model":"gpt-mini-alias","input":[]}`, origin: "gpt-mini-alias", actual: bound, model: bound},
		"another model":       {frame: `{"type":"response.create","model":"gpt-5","input":[]}`, origin: bound, actual: bound, denied: true},
		// Without a model of the handshake (no ?model=) there is nothing to enforce.
		"nothing bound":  {frame: `{"type":"response.create","model":"gpt-5","input":[]}`},
		"malformed JSON": {frame: `{not json`, origin: bound, actual: bound},
		"empty frame":    {frame: ``, origin: bound, actual: bound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			requireGuardedFrame(t, func(frame []byte) ([]byte, error) {
				return enforceResponseCreateModel(frame, tc.origin, tc.actual)
			}, tc.frame, tc.model, tc.denied)
		})
	}
}

// TestEnforceRealtimeSessionUpdate checks that session.update cannot change the model of a
// Realtime connection, and that every other frame passes.
func TestEnforceRealtimeSessionUpdate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		frame  string
		denied bool
	}{
		"another event":   {frame: `{"type":"conversation.item.create","item":{"type":"message"}}`},
		"without a model": {frame: `{"type":"session.update","session":{"instructions":"be brief"}}`},
		"another model":   {frame: `{"type":"session.update","session":{"model":"gpt-4o-realtime-preview","instructions":"x"}}`, denied: true},
		"malformed JSON":  {frame: `{not json`},
		"no session":      {frame: `{"type":"session.update"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			requireGuardedFrame(t, func(frame []byte) ([]byte, error) {
				return enforceRealtimeSessionUpdate(frame, "gpt-realtime", "", false)
			}, tc.frame, "", tc.denied)
		})
	}
}

// TestModelSwitchErrorEventShape checks the error event that client SDKs parse.
func TestModelSwitchErrorEventShape(t *testing.T) {
	t.Parallel()
	const message = `client model "gpt-5" does not match handshake-bound model "gpt-4o-mini"`
	require.JSONEq(t, `{"type":"error","error":{"type":"invalid_request_error","code":"model_switch_denied",
		"message":"client model \"gpt-5\" does not match handshake-bound model \"gpt-4o-mini\""}}`,
		string(wsErrorFrame(modelSwitchDeniedCode, message)))
}
