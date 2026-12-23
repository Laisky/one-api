package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/tracing"
	relaymodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

var errUpstreamEmbeddingResponse = errors.New("upstream embedding response error")

// Use shared constants from openai_compatible package
const (
	dataPrefix       = openai_compatible.DataPrefix
	done             = openai_compatible.Done
	dataPrefixLength = openai_compatible.DataPrefixLength
)

// Optionally: record when upstream streaming is completed (non-standard event)
func recordUpstreamCompleted(c *gin.Context) {
	// Only attempt to record trace timestamp when DB is initialized. In tests or
	// lightweight environments the global DB may be nil which would cause a
	// panic inside the model package. Guard to keep handler robust.
	if relaymodel.DB == nil {
		return
	}
	tracing.RecordTraceTimestamp(c, relaymodel.TimestampUpstreamCompleted)
}

// readAnswer reads and closes a buffered answer. Parameters: c is the request context, resp the
// provider's answer and kind the name of the answer in the error codes. Returns: the body, or
// the failure.
func readAnswer(c *gin.Context, resp *http.Response, kind string) ([]byte, *model.ErrorWithStatusCode) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ErrorWrapper(err, "read_"+kind+"_body_failed", http.StatusInternalServerError)
	}
	if err := resp.Body.Close(); err != nil {
		return nil, ErrorWrapper(err, "close_"+kind+"_body_failed", http.StatusInternalServerError)
	}
	gmw.GetLogger(c).Debug("got buffered answer from upstream",
		zap.Int("status_code", resp.StatusCode), zap.String("content_type", resp.Header.Get("Content-Type")),
		zap.Int("body_bytes", len(body)), zap.Bool("body_logging_suppressed", true))
	return body, nil
}

// writeAnswer sends a buffered answer with the provider's status and headers, except those that
// describe how the provider sent its body. Parameters: c is the request context, resp the
// provider's answer, contentType the type of body, empty to keep the provider's, and body the
// answer. Returns: the failure of the delivery, nil without one.
func writeAnswer(c *gin.Context, resp *http.Response, contentType string, body []byte) *model.ErrorWithStatusCode {
	headers := c.Writer.Header()
	for name, values := range resp.Header {
		switch http.CanonicalHeaderKey(name) {
		case "Content-Length", "Transfer-Encoding", "Content-Encoding":
			continue
		}
		for _, value := range values {
			headers.Add(name, value)
		}
	}
	if contentType != "" {
		headers.Set("Content-Type", contentType)
	}
	headers.Set("Content-Length", strconv.Itoa(len(body)))
	gmw.GetLogger(c).Debug("send buffered answer to client",
		zap.String("original_content_length", resp.Header.Get("Content-Length")), zap.Int("body_bytes", len(body)))
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err := c.Writer.Write(body); err != nil {
		return ErrorWrapper(err, "write_response_body_failed", http.StatusInternalServerError)
	}
	return nil
}

// Handler relays a buffered Chat answer; one without choices passes unchanged. Parameters: c is
// the request context, resp the answer, promptTokens the admitted prompt and modelName the model
// whose tokenizer applies. Returns: the failure if any, and the usage, which also a failed
// delivery has. It is nil for an answer that shows neither choices nor counters.
func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	body, failure := readAnswer(c, resp, "response")
	if failure != nil {
		return failure, nil
	}
	var answer SlimTextResponse
	if err := json.Unmarshal(body, &answer); err != nil {
		return ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}
	if stated := answer.Error; stated != nil && (stated.Type != "" || stated.Message != "" && len(answer.Choices) == 0) {
		return &model.ErrorWithStatusCode{Error: *stated, StatusCode: resp.StatusCode}, nil
	}

	logger := gmw.GetLogger(c)
	if len(answer.Choices) == 0 {
		// Such a body can still carry a receipt; without one the caller keeps the
		// reservation.
		var usage *model.Usage
		if answer.Usage.PromptTokens > 0 && answer.Usage.CompletionTokens > 0 {
			calculateTokenUsage(logger, &answer, promptTokens, modelName)
			usage = &answer.Usage
		}
		return writeAnswer(c, resp, "", body), usage
	}

	for i := range answer.Choices {
		message := &answer.Choices[i].Message
		if reasoning := takeReasoning(message); reasoning != "" {
			message.SetReasoningContent(c.Query("reasoning_format"), reasoning)
		}
		toolnamesafe.RestoreToolCallNames(c, message.ToolCalls)
	}
	calculateTokenUsage(logger, &answer, promptTokens, modelName)
	if rewritten, err := json.Marshal(answer); err != nil {
		logger.Error("failed to marshal modified response body", zap.Error(err))
	} else {
		body = rewritten
	}
	return writeAnswer(c, resp, "", body), &answer.Usage
}

// EmbeddingUsageNotReported labels the charge of an embedding whose provider stated no
// token count.
const EmbeddingUsageNotReported = "embedding_usage_not_reported"

// EmbeddingHandler relays embeddings unchanged. When the provider omits the token count, it
// charges the gateway's own count plus a quarter, labelled EmbeddingUsageNotReported: a
// provider's tokenizer was seen to count up to a fifth more. Parameters: c is the request
// context, resp the answer, promptTokens the gateway's count and modelName the requested model.
// Returns: the failure if any, and the usage.
func EmbeddingHandler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	body, failure := readAnswer(c, resp, "embedding_response")
	if failure != nil {
		return failure, nil
	}
	if len(body) == 0 {
		return ErrorWrapper(errors.Errorf("empty embedding response body from upstream"), "empty_embedding_response", http.StatusInternalServerError), nil
	}
	// Named, because decoding errors show the type to the client.
	type embeddingAnswer struct {
		Data  []json.RawMessage `json:"data"` // vectors pass unread, as numbers or base64
		Usage model.Usage       `json:"usage"`
		Error *model.Error      `json:"error"`
	}
	var answer embeddingAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return ErrorWrapper(errors.WithStack(err), "unmarshal_embedding_response_failed", http.StatusInternalServerError), nil
	}
	if stated := answer.Error; stated != nil && stated.Type != "" {
		if stated.RawError == nil && stated.Message != "" {
			stated.RawError = errors.Wrap(errUpstreamEmbeddingResponse, stated.Message)
		}
		return &model.ErrorWithStatusCode{Error: *stated, StatusCode: resp.StatusCode}, nil
	}
	if len(answer.Data) == 0 {
		return ErrorWrapper(errors.Errorf("no embedding data in upstream response"), "missing_embedding_data", http.StatusInternalServerError), nil
	}

	usage := &answer.Usage
	if usage.PromptTokens == 0 && promptTokens > 0 {
		usage.PromptTokens = promptTokens + (promptTokens+3)/4
		usage.BillingUpperBoundReason = EmbeddingUsageNotReported
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	gmw.GetLogger(c).Debug("finalized embedding usage", zap.String("model", modelName),
		zap.Int("prompt_tokens", usage.PromptTokens), zap.Int("total_tokens", usage.TotalTokens))
	return writeAnswer(c, resp, "", body), usage
}

// takeReasoning returns the first reasoning field of a message and removes it. Parameter
// message is changed in place.
func takeReasoning(message *model.Message) string {
	for _, field := range []**string{&message.Reasoning, &message.ReasoningContent, &message.Thinking} {
		if *field != nil {
			reasoning := **field
			*field = nil
			return reasoning
		}
	}
	return ""
}

// calculateTokenUsage completes the usage of a buffered chat answer in place with
// openai_compatible.CompleteUsage, so a missing counter never discards the reported
// ones. Parameters: lg is the request logger, response the parsed answer, promptTokens
// the admitted prompt and modelName the model whose tokenizer applies.
func calculateTokenUsage(lg glog.Logger, response *SlimTextResponse, promptTokens int, modelName string) {
	usage := &response.Usage
	var visible openai_compatible.VisibleOutput
	if usage.CompletionTokens == 0 {
		visible = visibleChatOutput(response.Choices, modelName)
	}
	// Only a receipt that counts the prompt and agrees that nothing was generated
	// measures an empty answer.
	empty := usage.PromptTokens > 0 && usage.CompletionTokens == 0 && usage.TotalTokens == usage.PromptTokens && visible.Tokens == 0
	if !empty {
		*usage = openai_compatible.CompleteUsage(lg, *usage, promptTokens, visible, modelName)
	}
	usage.NormalizeCachedTokens()
	usage.NormalizeCacheWriteTokens()
}

// visibleChatOutput counts everything the provider generated that the answer
// shows: text, a refusal, reasoning and tool calls. Parameters: choices are the parsed choices
// and modelName selects the tokenizer. Returns: the local count.
func visibleChatOutput(choices []TextResponseChoice, modelName string) openai_compatible.VisibleOutput {
	var text strings.Builder
	visible := openai_compatible.VisibleOutput{}
	for i := range choices {
		generated, reasoning := choices[i].Message.GeneratedText()
		visible.Reasoning = visible.Reasoning || reasoning
		text.WriteString(generated)
	}
	visible.Tokens = CountTokenText(text.String(), modelName)
	return visible
}
