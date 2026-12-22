package tencent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestEmbeddingInputIsPromptUsage proves that the input tokens which Hunyuan reports for
// an embedding are charged as input, also when only their total is stated.
func TestEmbeddingInputIsPromptUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, counts := range map[string]string{"both": `{"PromptTokens":17,"TotalTokens":17}`, "total": `{"TotalTokens":17}`} {
		t.Run(name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/embeddings", nil)
			failure, usage := EmbeddingHandler(c, &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"Response":{"Data":[{"Embedding":[0.1],"Index":0}],"Usage":` + counts + `}}`))})
			require.Nil(t, failure)
			require.Equal(t, 17, usage.PromptTokens)
			require.Equal(t, 17, usage.TotalTokens)
		})
	}
}
