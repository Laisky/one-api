package xunfei

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// closableRecorder supplies CloseNotify for gin.Stream.
type closableRecorder struct {
	*httptest.ResponseRecorder
	closed chan bool
}

// CloseNotify returns the connection's notification channel, which never fires.
func (r *closableRecorder) CloseNotify() <-chan bool { return r.closed }

// TestAnswerUsage proves that the counts of Spark frames win, and that an answer whose
// connection ends before the last frame is charged for all text and tool-call
// arguments it delivered and labeled as an estimate.
func TestAnswerUsage(t *testing.T) {
	const name = "Spark-Max"
	text := strings.TrimSpace(strings.Repeat("The quick brown fox jumps. ", 20))
	arguments := `{"city":"` + strings.Repeat("Llanfairpwllgwyngyll ", 20) + `"}`
	frame := func(item ChatResponseTextItem, status int, usage model.Usage) ChatResponse {
		var answer ChatResponse
		answer.Payload.Choices.Status = status
		answer.Payload.Choices.Text = []ChatResponseTextItem{item}
		answer.Payload.Usage.Text = usage
		return answer
	}
	spoken := frame(ChatResponseTextItem{Role: "assistant", Content: text}, 1, model.Usage{})
	call := frame(ChatResponseTextItem{Role: "assistant", FunctionCall: &model.Function{Name: "weather", Arguments: arguments}}, 2, model.Usage{})
	last := frame(ChatResponseTextItem{Role: "assistant"}, 2, model.Usage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100})
	words, called := openai.CountTokenText(text, name), openai.CountTokenText(arguments, name)
	for label, tc := range map[string]struct {
		frames             []ChatResponse
		prompt, completion int
		estimated          bool
	}{
		"reported":  {[]ChatResponse{spoken, last}, 1000, 100, false},
		"cut":       {[]ChatResponse{spoken}, 77, words, true},
		"tool_call": {[]ChatResponse{call}, 77, called, true},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(label+map[bool]string{false: "/buffered", true: "/stream"}[stream], func(t *testing.T) {
				gin.SetMode(gin.TestMode)
				recorder := &closableRecorder{ResponseRecorder: httptest.NewRecorder(), closed: make(chan bool)}
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				c.Set(ctxkey.Meta, &meta.Meta{ActualModelName: name, PromptTokens: 77, IsStream: stream})
				frames, stop := make(chan ChatResponse), make(chan bool)
				go func() {
					for _, item := range tc.frames {
						frames <- item
					}
					stop <- true
				}()
				answer := bufferAnswer
				if stream {
					answer = streamAnswer
				}
				failure, usage := answer(c, frames, stop)
				require.Nil(t, failure)
				usage = openai_compatible.CompleteDeliveredUsage(c, usage)
				require.NotNil(t, usage)
				require.Equal(t, tc.prompt, usage.PromptTokens)
				require.Equal(t, tc.completion, usage.CompletionTokens)
				require.Equal(t, tc.estimated, usage.BillingEstimateReason != "")
				if label == "tool_call" {
					require.Contains(t, recorder.Body.String(), "Llanfairpwllgwyngyll", "the client receives the tool call")
					require.Contains(t, recorder.Body.String(), `"finish_reason":"tool_calls"`, "the client knows that the answer asks for a result")
				}
			})
		}
	}
}
