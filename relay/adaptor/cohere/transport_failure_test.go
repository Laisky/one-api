package cohere

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// TestHandlerTransportFailures checks the errors and the kept usage of a broken transport.
func TestHandlerTransportFailures(t *testing.T) {
	chat := func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
		return Handler(c, resp, 5, "fixture")
	}
	handlertest.RunBrokenAnswers(t, "cohere.Handler", chat)
	usage := handlertest.RunLostClient(t, "cohere.Handler", `{"id":"response-1","finish_reason":"COMPLETE","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]},"usage":{"tokens":{"input_tokens":7,"output_tokens":3}}}`, chat)
	require.Equal(t, 7, usage.PromptTokens)
	require.Nil(t, handlertest.RunUnclosableStream(t, "cohere.StreamHandler", func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
		return StreamHandler(c, resp, 5, "fixture")
	}))
}

// TestExternalEmbeddingErrorsStack preserves error identity and billing on response failures.
func TestExternalEmbeddingErrorsStack(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
	}{
		{"read", "read_embedding_response", http.StatusBadGateway},
		{"decode", "invalid_embedding_response", http.StatusBadGateway},
		{"write", "write_embedding_response", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/embeddings", nil)
			cause := &handlertest.Failure{}
			payload := `{"embeddings":{"float":[[1]]},"meta":{"billed_units":{"input_tokens":7}}}`
			if tc.name == "decode" {
				payload = "{"
			}
			body := handlertest.NewBody(payload)
			if tc.name == "read" {
				body.ReadErr = cause
			}
			if tc.name == "write" {
				c.Writer = &handlertest.Writer{ResponseWriter: c.Writer, Err: cause}
			}
			usage, failure := embedResponse(c, &http.Response{StatusCode: 200, Header: make(http.Header), Body: body}, &meta.Meta{ActualModelName: "fixture"})
			require.NotNil(t, failure)
			require.Equal(t, tc.status, failure.StatusCode)
			require.Equal(t, tc.code, failure.Code)
			require.Equal(t, 1, body.Closes)
			if tc.name == "decode" {
				var syntax *json.SyntaxError
				require.ErrorAs(t, failure.RawError, &syntax)
				require.Equal(t, "unexpected end of JSON input", failure.Message)
			} else {
				require.ErrorIs(t, failure.RawError, cause)
				require.Equal(t, cause.Error(), failure.Message)
			}
			if tc.name == "write" {
				require.NotNil(t, usage)
				require.Equal(t, 7, usage.PromptTokens)
			} else {
				require.Nil(t, usage)
			}
			require.Contains(t, fmt.Sprintf("%+v", failure.RawError), "cohere.embedResponse")
		})
	}
}

// TestExternalRerankWriteErrorStack retains the measured receipt when delivery fails.
func TestExternalRerankWriteErrorStack(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/rerank", nil)
	cause := &handlertest.Failure{}
	c.Writer = &handlertest.Writer{ResponseWriter: c.Writer, Err: cause}
	body := handlertest.NewBody(`{"results":[],"meta":{"billed_units":{"search_units":3},"tokens":{"input_tokens":11}}}`)
	failure, usage := RerankHandler(c, &http.Response{StatusCode: 200, Body: body}, &meta.Meta{ActualModelName: "fixture"})
	require.NotNil(t, failure)
	require.Equal(t, http.StatusInternalServerError, failure.StatusCode)
	require.Equal(t, "write_response_body_failed", failure.Code)
	require.Equal(t, cause.Error(), failure.Message)
	require.ErrorIs(t, failure.RawError, cause)
	require.NotNil(t, usage)
	require.NotNil(t, usage.BilledSearchUnits)
	require.EqualValues(t, 3, *usage.BilledSearchUnits)
	require.Equal(t, 11, usage.PromptTokens)
	require.Equal(t, 1, body.Closes)
	require.Contains(t, fmt.Sprintf("%+v", failure.RawError), "cohere.RerankHandler")
}
