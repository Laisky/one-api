package relaymode

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGetByPathDecisions verifies that only the exact Decisions path selects the
// mode, so a sub-path can never be billed as a decision. Parameters: t is the test
// handle.
func TestGetByPathDecisions(t *testing.T) {
	t.Parallel()

	require.Equal(t, Decisions, GetByPath("/v1/decisions"))
	for _, path := range []string{"/v1/decisions/", "/v1/decisions/dec_1", "/v1/decisionsx", "/v1/decision", "/decisions"} {
		require.NotEqual(t, Decisions, GetByPath(path), "path %q", path)
	}
	require.Equal(t, "decisions", String(Decisions))
	require.Greater(t, Decisions, Live, "Decisions must be appended so existing mode values do not shift")
}
