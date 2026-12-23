package ollama

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestReportedCountsAreUsed proves that an embedding pays the input tokens that Ollama
// counted, and that a thinking model's reasoning reaches the client.
func TestReportedCountsAreUsed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reply := func(body string) (*gin.Context, *httptest.ResponseRecorder, *http.Response) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/embeddings", nil)
		return c, recorder, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	}
	c, recorder, resp := reply(`{"model":"nomic-embed-text","embeddings":[[0.1,0.2]],"prompt_eval_count":17}`)
	failure, usage := EmbeddingHandler(c, resp)
	require.Nil(t, failure)
	require.Equal(t, 17, usage.PromptTokens)
	require.Equal(t, 17, usage.TotalTokens)
	require.Contains(t, recorder.Body.String(), `"prompt_tokens":17`)

	c, recorder, resp = reply(`{"model":"qwen3","message":{"role":"assistant","content":"42","thinking":"six times seven"},"done":true,"prompt_eval_count":11,"eval_count":9}`)
	failure, usage = Handler(c, resp)
	require.Nil(t, failure)
	require.Equal(t, 11, usage.PromptTokens)
	require.Equal(t, 9, usage.CompletionTokens, "eval_count includes the thinking")
	require.Empty(t, usage.BillingEstimateReason)
	require.Contains(t, recorder.Body.String(), `"reasoning_content":"six times seven"`)
}
