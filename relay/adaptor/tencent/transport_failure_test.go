package tencent

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
	"github.com/Laisky/one-api/relay/model"
)

// TestHandlerTransportFailures checks the errors and the kept usage of a broken transport.
func TestHandlerTransportFailures(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		chat := func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
			return Handler(c, resp, "hunyuan-pro", 7)
		}
		handlertest.RunBrokenAnswers(t, "tencent.Handler", chat)
		handlertest.RunLostClient(t, "tencent.Handler", "{}", chat)
	})
	t.Run("embedding", func(t *testing.T) {
		handlertest.RunBrokenDecodedAnswers(t, "tencent.EmbeddingHandler", EmbeddingHandler)
		usage := handlertest.RunLostClient(t, "tencent.EmbeddingHandler", `{"Response":{"Usage":{"TotalTokens":11}}}`, EmbeddingHandler)
		require.Equal(t, 11, usage.TotalTokens)
	})
	handlertest.RunUnclosableStream(t, "tencent.StreamHandler", func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
		return StreamHandler(c, resp, "hunyuan-pro", 7)
	})
}
