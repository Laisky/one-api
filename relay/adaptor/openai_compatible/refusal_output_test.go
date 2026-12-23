package openai_compatible

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestRefusalCountsAsOutput proves that a refusal without a receipt costs as many
// tokens as the same text in the content field, streamed or not.
func TestRefusalCountsAsOutput(t *testing.T) {
	text := strings.TrimSpace(strings.Repeat("I cannot help with that request. ", 40))
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			count := func(field string) int {
				body := fmt.Sprintf(`{"id":"c","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant",%q:%q}}]}`, field, text)
				handle := Handler
				if stream {
					body = fmt.Sprintf("data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{%q:%q}}]}\n\ndata: [DONE]\n\n", field, text)
					handle = StreamHandler
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				apiErr, usage := handle(c, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, 10, "gpt-4")
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				return usage.CompletionTokens
			}
			require.Greater(t, count("content"), 100)
			require.Equal(t, count("content"), count("refusal"))
		})
	}
}
