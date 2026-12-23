package middleware

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNormalizePathDecisions verifies that Decisions traffic has its own metrics
// label and that look-alike paths cannot create more. Parameters: t is the test
// handle.
func TestNormalizePathDecisions(t *testing.T) {
	t.Parallel()

	require.Equal(t, "/v1/decisions", normalizePath("/v1/decisions"))
	require.Equal(t, "/v1/other", normalizePath("/v1/decisions/dec_1"))
}
