package deepinfra

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBuildDeepInfraErrorNeverEchoesRawDetail requires an unrecognized detail
// value to fall back to the status text instead of its raw JSON.
func TestBuildDeepInfraErrorNeverEchoesRawDetail(t *testing.T) {
	t.Parallel()
	const secret = "internal-account-123"
	err := buildDeepInfraError([]byte(`{"detail":{"account":"`+secret+`"}}`), http.StatusBadGateway)
	require.Equal(t, http.StatusBadGateway, err.StatusCode)
	require.Equal(t, http.StatusText(http.StatusBadGateway), err.Message)
	require.NotContains(t, err.Message, secret)
}
