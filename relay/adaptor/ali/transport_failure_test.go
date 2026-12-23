package ali

import (
	"testing"

	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
)

// TestHandlerTransportFailures checks the errors and the kept usage of a broken transport.
func TestHandlerTransportFailures(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		handlertest.RunBrokenAnswers(t, "ali.Handler", Handler)
		handlertest.RunLostClient(t, "ali.Handler", "{}", Handler)
	})
	t.Run("embedding", func(t *testing.T) {
		handlertest.RunBrokenDecodedAnswers(t, "ali.EmbeddingHandler", EmbeddingHandler)
		handlertest.RunLostClient(t, "ali.EmbeddingHandler", "{}", EmbeddingHandler)
	})
	handlertest.RunUnclosableStream(t, "ali.StreamHandler", StreamHandler)
}
