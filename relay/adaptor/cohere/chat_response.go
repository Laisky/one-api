package cohere

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// Finish reasons of Cohere's v2 chat API.
const (
	finishToolCall  = "TOOL_CALL"
	finishMaxTokens = "MAX_TOKENS"
	finishTimeout   = "TIMEOUT"
	finishError     = "ERROR"
)

// chatReply is the buffered answer of POST /v2/chat. An error body has a text in
// place of the message object.
type chatReply struct {
	ID           string          `json:"id"`
	FinishReason string          `json:"finish_reason"`
	Message      json.RawMessage `json:"message"`
	Usage        *chatUsage      `json:"usage"`
}

// chatReplyMessage is the assistant message of an answer.
type chatReplyMessage struct {
	Content   []chatContent  `json:"content"`
	ToolPlan  string         `json:"tool_plan"`
	ToolCalls []ChatToolCall `json:"tool_calls"`
}

// chatContent is a text or thinking part, or the piece of one in a stream.
type chatContent struct {
	Text     string `json:"text"`
	Thinking string `json:"thinking"`
}

// chatUsage is the receipt of a chat answer. Cohere charges the billed units. The
// tokens are what the model processed, including the provider's own prompt.
type chatUsage struct {
	BilledUnits chatUnits `json:"billed_units"`
	Tokens      chatUnits `json:"tokens"`
}

// chatUnits is one pair of counts. The schema types them as fractional numbers.
type chatUnits struct {
	InputTokens  *float64 `json:"input_tokens"`
	OutputTokens *float64 `json:"output_tokens"`
}

// usage returns the counts to charge: the billed units, else the processed tokens.
// Returns: the usage and whether the provider stated both billed counts, which then
// are exact even when one is zero.
func (u *chatUsage) usage() (model.Usage, bool) {
	if u == nil {
		return model.Usage{}, false
	}
	count := func(billed, processed *float64) int {
		value := billed
		if value == nil {
			value = processed
		}
		if value == nil || *value <= 0 || math.IsNaN(*value) || *value > math.MaxInt32 {
			return 0
		}
		return int(math.Ceil(*value))
	}
	usage := model.Usage{
		PromptTokens:     count(u.BilledUnits.InputTokens, u.Tokens.InputTokens),
		CompletionTokens: count(u.BilledUnits.OutputTokens, u.Tokens.OutputTokens),
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage, u.BilledUnits.InputTokens != nil && u.BilledUnits.OutputTokens != nil
}

// settle returns the usage of a finished or interrupted answer. Counts that the
// provider did not state are estimated from everything the answer showed, which labels
// the usage. Parameters: c carries the request logger, shown is the text, reasoning
// and tool arguments of the answer, reasoning states whether it showed reasoning,
// promptTokens is the admitted prompt and modelName selects the tokenizer. Returns:
// the usage, never nil.
func (u *chatUsage) settle(c *gin.Context, shown string, reasoning bool, promptTokens int, modelName string) *model.Usage {
	usage, exact := u.usage()
	if exact {
		return &usage
	}
	return openai.CompleteTextUsage(c, usage, shown, reasoning, &meta.Meta{PromptTokens: promptTokens, ActualModelName: modelName})
}

// chatFinishReason maps a finish reason to Chat's. Parameters: reason is Cohere's.
// Returns: Chat's reason; an answer that ran out of time is incomplete like one that
// ran out of tokens.
func chatFinishReason(reason string) string {
	switch reason {
	case finishToolCall:
		return "tool_calls"
	case finishMaxTokens, finishTimeout:
		return "length"
	default: // COMPLETE and STOP_SEQUENCE
		return "stop"
	}
}

// failedGeneration is the error of an answer that Cohere ended with an internal
// error after it had accepted the request. Parameters: detail is the provider's text,
// if any. Returns: a provider-marked HTTP 502.
func failedGeneration(detail string) *model.ErrorWithStatusCode {
	if detail = strings.TrimSpace(detail); detail == "" {
		detail = "Cohere failed to generate the answer"
	}
	return model.NewUpstreamError(http.StatusBadGateway, detail, model.ErrorTypeUpstream, "generation_failed")
}

// Handler renders a buffered v2 answer as a Chat completion. Parameters: c is the
// request context, resp the provider response, promptTokens the admitted prompt and
// modelName the model the client sees. Returns: an error or nil, and the usage to
// charge, which is present whenever the provider generated something.
func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "read_response_body_failed", http.StatusInternalServerError), nil
	}
	if err = resp.Body.Close(); err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), nil
	}
	var reply chatReply
	if err = json.Unmarshal(responseBody, &reply); err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}
	var failure string
	if json.Unmarshal(reply.Message, &failure) == nil || reply.ID == "" {
		// Cohere's answer carries no response: its message describes the
		// provider's failure, so the error is provider-marked.
		return model.NewUpstreamError(resp.StatusCode, failure, model.ErrorType(failure), resp.StatusCode), nil
	}
	var message chatReplyMessage
	if err = json.Unmarshal(reply.Message, &message); err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}

	answer, shown, reasoning := convertReplyMessage(c, &message)
	if reply.FinishReason == finishError {
		usage := reply.Usage.settle(c, shown, reasoning, promptTokens, modelName)
		if usage.PromptTokens+usage.CompletionTokens == 0 || (shown == "" && usage.BillingEstimateReason != "") {
			usage = nil // nothing was generated or billed
		}
		return failedGeneration(""), usage
	}
	usage := reply.Usage.settle(c, shown, reasoning, promptTokens, modelName)
	completion := openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Model:   modelName,
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: []openai.TextResponseChoice{{Message: answer, FinishReason: chatFinishReason(reply.FinishReason)}},
		Usage:   *usage,
	}
	payload, err := json.Marshal(completion)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "marshal_response_body_failed", http.StatusInternalServerError), usage
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err = c.Writer.Write(payload); err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "write_response_body_failed", http.StatusInternalServerError), usage
	}
	return nil, usage
}

// convertReplyMessage converts the assistant message of a buffered answer. Thinking
// and the tool plan are the model's reasoning. Parameters: c selects the reasoning
// member and restores tool names, and message is Cohere's message. Returns: the Chat
// message, everything it shows for an estimate, and whether it shows reasoning.
func convertReplyMessage(c *gin.Context, message *chatReplyMessage) (model.Message, string, bool) {
	var text, thought, arguments strings.Builder
	for _, part := range message.Content {
		text.WriteString(part.Text)
		thought.WriteString(part.Thinking)
	}
	thought.WriteString(message.ToolPlan)
	answer := model.Message{Role: "assistant"}
	if text.Len() > 0 || len(message.ToolCalls) == 0 {
		answer.Content = text.String()
	}
	if thought.Len() > 0 {
		answer.SetReasoningContent(c.Query("reasoning_format"), thought.String())
	}
	for _, call := range message.ToolCalls {
		if strings.TrimSpace(call.Function.Arguments) == "" {
			call.Function.Arguments = "{}"
		}
		arguments.WriteString(call.Function.Name + call.Function.Arguments)
		answer.ToolCalls = append(answer.ToolCalls, model.Tool{Id: call.ID, Type: "function",
			Function: &model.Function{Name: call.Function.Name, Arguments: call.Function.Arguments}})
	}
	toolnamesafe.RestoreToolCallNames(c, answer.ToolCalls)
	return answer, thought.String() + text.String() + arguments.String(), thought.Len() > 0
}
