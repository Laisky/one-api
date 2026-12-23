package anthropic

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestClaude52StandardBillingBoundary rejects unpriced speed modes before upstream dispatch
// and forwards the speeds the Claude API sells unchanged.
func TestClaude52StandardBillingBoundary(t *testing.T) {
	for _, name := range []string{"claude-fable-5-2", "claude-mythos-5-2"} {
		for speed, served := range map[string]bool{`"fast"`: true, `null`: true, `"standard"`: true, `"future"`: false, `true`: false} {
			t.Run(name+"/"+speed, func(t *testing.T) {
				raw := `{"model":"` + name + `","speed":` + speed + `,"messages":[]}`
				body, err := PrepareRequestBody(nil, name, strings.NewReader(raw))
				if !served {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				got, err := io.ReadAll(body)
				require.NoError(t, err)
				require.Equal(t, raw, string(got))
			})
		}
	}
}

// TestClaude52OpaqueReplay preserves native blocks, numeric precision, and legacy request behavior.
func TestClaude52OpaqueReplay(t *testing.T) {
	for _, name := range []string{"claude-fable-5-2", "claude-mythos-5-2", "claude-sonnet-4", "custom-model"} {
		for _, speed := range []string{"", `,"speed":"standard"`} {
			raw := `{"model":"` + name + `","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"opaque <>&","signature":"signed"},{"type":"redacted_thinking","data":"opaque"}]}],"future":{"id":9007199254740993}` + speed + `}`
			body, err := PrepareRequestBody(nil, name, strings.NewReader(raw))
			require.NoError(t, err)
			got, err := io.ReadAll(body)
			require.NoError(t, err)
			require.Equal(t, raw, string(got))
		}
	}
	// Unknown models keep their reader, but have no fast-mode tariff, so fast
	// requests are refused for them (see ProcessingPolicy).
	original := strings.NewReader(`{"speed":"standard"}`)
	got, err := PrepareRequestBody(nil, "custom-model", original)
	require.NoError(t, err)
	require.Same(t, original, got)
	_, err = PrepareRequestBody(nil, "custom-model", strings.NewReader(`{"speed":"fast"}`))
	require.ErrorContains(t, err, "fast mode")
}
