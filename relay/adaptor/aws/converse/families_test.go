package converse

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/Laisky/one-api/relay/adaptor/aws/internal/bedrocktest"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// families lists every family with one of its models. TestConverseFamilies of the parent
// package pins their requests, answers, streams and usage.
var families = map[string]*Family{
	"command-r-plus": Cohere, "deepseek-v3.1": DeepSeek, "llama3-3-70b-128k": Llama3, "mistral-large-2402": Mistral,
	"gpt-oss-120b": OpenAI, "qwen3-32b": Qwen, "palmyra-x5": Writer,
}

// TestPaidCallContract proves for every family that a paid call is sent once, that only a
// proven rejection releases its reservation and that delivered work is always billed.
func TestPaidCallContract(t *testing.T) {
	for model, family := range families {
		target := bedrocktest.Target{
			NewAdapter: func() utils.AwsAdapter { return family },
			NewRequest: func() *relaymodel.GeneralOpenAIRequest {
				return &relaymodel.GeneralOpenAIRequest{Model: model, MaxTokens: 256,
					Messages: []relaymodel.Message{{Role: "user", Content: "What is the capital of France?"}}}
			},
		}
		t.Run(model, func(t *testing.T) {
			bedrocktest.RequireFailureContract(t, target)
			if family.receiptOnly {
				target.Stream = true
				bedrocktest.RequireBrokenStreams(t, target, bedrocktest.Event(t, "messageStart", map[string]any{"role": "assistant"}),
					bedrocktest.Event(t, "contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": bedrocktest.Answer}}))
				return
			}
			bedrocktest.RequireConverseContract(t, target)
		})
	}
}

// TestConvertedRequestContent proves which families show quota admission the content parts
// of a message, with their cache controls, and which only the text.
func TestConvertedRequestContent(t *testing.T) {
	parts := []any{map[string]any{"type": "text", "text": "Hi", "cache_control": map[string]any{"type": "ephemeral"}}}
	for model, family := range families {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		converted, err := family.ConvertRequest(c, relaymode.ChatCompletions,
			&relaymodel.GeneralOpenAIRequest{Model: model, Messages: []relaymodel.Message{{Role: "user", Content: parts}}})
		require.NoError(t, err)
		if family == Llama3 || family == Writer {
			require.Equal(t, parts, converted.(*Request).Messages[0].Content, model)
		} else {
			require.Equal(t, "Hi", converted.(*Request).Messages[0].Content, model)
		}
	}
}

// TestBufferedAnswerID proves which families name a buffered answer after the distributed
// trace.
func TestBufferedAnswerID(t *testing.T) {
	traceID := trace.TraceID{1, 2, 3}
	for model, family := range families {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		c.Request = c.Request.WithContext(trace.ContextWithSpanContext(c.Request.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: trace.SpanID{4}})))
		raw, err := json.Marshal(family.chatAnswer(c, &bedrockruntime.ConverseOutput{}, model, &relaymodel.Usage{}))
		require.NoError(t, err)
		var answer struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(raw, &answer))
		distributed := family == Cohere || family == Mistral || family == Qwen
		require.Equal(t, distributed, answer.ID == "chatcmpl-oneapi-"+traceID.String(), "%s: %s", model, answer.ID)
	}
}
