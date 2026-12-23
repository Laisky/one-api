package zhipu

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
)

// TestHandlersKeepUsageOfLostClient checks the error and the kept usage of a client that
// went away.
func TestHandlersKeepUsageOfLostClient(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		usage := handlertest.RunLostClient(t, "zhipu.Handler", `{"success":true,"data":{"usage":{"total_tokens":11}}}`, Handler)
		require.Equal(t, 11, usage.TotalTokens)
	})
	t.Run("embedding", func(t *testing.T) {
		usage := handlertest.RunLostClient(t, "zhipu.EmbeddingsHandler", `{"usage":{"total_tokens":11}}`, EmbeddingsHandler)
		require.Equal(t, 11, usage.TotalTokens)
	})
}
