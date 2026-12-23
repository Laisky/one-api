package baidu

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
	"github.com/Laisky/one-api/relay/model"
)

// TestHandlerTransportFailures checks the errors and the kept usage of a broken transport.
func TestHandlerTransportFailures(t *testing.T) {
	for _, tc := range []struct {
		name, frame, answer string
		handle              handlertest.Handler[model.Usage]
	}{
		{"chat", "baidu.Handler", `{"id":"id","result":"hello","usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`, Handler},
		{"embedding", "baidu.EmbeddingHandler", `{"data":[{"object":"embedding","index":0,"embedding":[1]}],"usage":{"prompt_tokens":7,"total_tokens":7}}`, EmbeddingHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handlertest.RunBrokenAnswers(t, tc.frame, tc.handle)
			require.Equal(t, 7, handlertest.RunLostClient(t, tc.frame, tc.answer, tc.handle).PromptTokens)
		})
	}
	require.Nil(t, handlertest.RunUnclosableStream(t, "baidu.StreamHandler", StreamHandler))
}
