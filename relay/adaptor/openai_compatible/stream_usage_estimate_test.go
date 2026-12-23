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

	"github.com/Laisky/one-api/relay/model"
)

// TestStreamWithoutUsageCountsReasoningAndTools verifies the estimate of a stream
// that no quota tracker observes: reasoning text and tool-call arguments are output
// like the text, and a reported count is kept beside the missing one.
func TestStreamWithoutUsageCountsReasoningAndTools(t *testing.T) {
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 10)
	count := CountTokenText(text, "fixture")
	require.Positive(t, count)
	for name, tc := range map[string]struct {
		usage              string
		prompt, completion int
		estimate           model.OutputEstimate
	}{
		"none":              {"", 7, 3 * count, model.OutputWithReasoning},
		"prompt_only":       {`{"prompt_tokens":32}`, 32, 3 * count, model.OutputWithReasoning},
		"completion_only":   {`{"completion_tokens":900}`, 7, 900, model.OutputReported},
		"output_from_total": {`{"prompt_tokens":32,"total_tokens":1032}`, 32, 1000, model.OutputReported},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			stream := fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":%q}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", text, text) +
				fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c\",\"type\":\"function\",\"function\":{\"arguments\":%q}}]}}]}\n\n", text)
			if tc.usage != "" {
				stream += "data: {\"choices\":[],\"usage\":" + tc.usage + "}\n\n"
			}
			failure, usage := UnifiedStreamProcessing(c, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(stream + "data: [DONE]\n\n"))}, 7, "fixture", false)
			require.Nil(t, failure)
			require.NotNil(t, usage)
			require.Equal(t, tc.prompt, usage.PromptTokens)
			require.InDelta(t, tc.completion, usage.CompletionTokens, 3)
			require.Equal(t, tc.estimate, usage.OutputEstimate)
			require.NotEmpty(t, usage.BillingEstimateReason)
		})
	}
}
