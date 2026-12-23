package openai_compatible

import (
	"cmp"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
)

const (
	DataPrefix       = "data: "
	DataPrefixLength = len(DataPrefix)
	Done             = "[DONE]"
)

// ChatCompletionsStreamResponse represents the streaming response structure
type ChatCompletionsStreamResponse struct {
	Id      string                                `json:"id"`
	Object  string                                `json:"object"`
	Created int64                                 `json:"created"`
	Model   string                                `json:"model"`
	Choices []ChatCompletionsStreamResponseChoice `json:"choices"`
	Usage   *model.Usage                          `json:"usage,omitempty"`
	// WebSearch lists the results of the web search that Zhipu ran for the answer.
	WebSearch model.AnswerDetails `json:"web_search,omitempty"`
	// UsageRestated records that decoding changed the provider's counters
	// (model.Usage.RestateFromTotal), so the original bytes must not be forwarded.
	UsageRestated bool `json:"-"`
}

type ChatCompletionsStreamResponseChoice struct {
	Index        int           `json:"index"`
	Delta        model.Message `json:"delta"`
	FinishReason *string       `json:"finish_reason"`
}

// StreamRewriteHandler allows controllers to intercept streaming ChatCompletion
// chunks and rewrite them into alternative SSE formats (e.g., Response API) before
// they are flushed to the client.
type StreamRewriteHandler interface {
	// HandleChunk is invoked for each parsed streaming chunk. Returning handled=true
	// suppresses the default OpenAI-compatible forwarding logic for that chunk. When
	// doneRendered=true the pipeline also marks the downstream stream as completed.
	HandleChunk(c *gin.Context, chunk *ChatCompletionsStreamResponse) (handled bool, doneRendered bool)

	// HandleUpstreamDone is called when the upstream emits the terminal "data: [DONE]"
	// sentinel. Returning handled=true prevents the default handler from forwarding it.
	HandleUpstreamDone(c *gin.Context) (handled bool, doneRendered bool)

	// HandleDone runs after the upstream stream ends and usage has been finalized,
	// allowing the rewriter to emit terminal events. Returning handled=true suppresses
	// the default [DONE] emission.
	HandleDone(c *gin.Context) (handled bool, doneRendered bool)

	// FinalizeUsage provides the computed usage information so the rewriter can embed
	// accurate billing metrics in the terminating payload.
	FinalizeUsage(usage *model.Usage)
}

// SlimTextResponse represents the non-streaming response structure
type SlimTextResponse struct {
	Choices     []TextResponseChoice `json:"choices"`
	model.Usage `json:"usage"`
	Error       *model.Error `json:"error,omitempty"`
	// ChatCompletionIdentity keeps the provider's root identity fields when the
	// handler re-renders this struct for the client.
	model.ChatCompletionIdentity
}

type TextResponseChoice struct {
	Index        int           `json:"index"`
	Message      model.Message `json:"message"`
	FinishReason string        `json:"finish_reason"`
}

// NormalizeDataLine normalizes SSE data lines
func NormalizeDataLine(data string) string {
	if strings.HasPrefix(data, "data:") {
		content := strings.TrimLeft(data[len("data:"):], " ")
		return "data: " + content
	}
	return data
}

// ErrorWrapper creates an error response
func ErrorWrapper(err error, code string, statusCode int) *model.ErrorWithStatusCode {
	return &model.ErrorWithStatusCode{
		Error: model.Error{
			Message:  err.Error(),
			Type:     model.ErrorTypeOneAPI,
			Code:     code,
			RawError: err,
		},
		StatusCode: statusCode,
	}
}

// UpstreamErrorWrapper creates the same client-visible error as ErrorWrapper for
// a failure the provider reported with its own HTTP status, for example a
// non-2xx response whose body is deliberately not exposed. The JSON payload keeps
// type one_api_error, the code and the message unchanged; only the server-side
// FromUpstream provenance is set. IsOneAPIError then reports false, so relay
// classifiers attribute the failure to the channel: provider 429 and 5xx advance
// the adaptive ability cooldown instead of taking the legacy fixed fallback or
// being skipped as a one-api internal error. Use ErrorWrapper only for failures
// one-api produced itself, including transport failures with no provider status.
//
// Parameters:
//   - err: the failure description; it becomes Message and RawError.
//   - code: the stable error code exposed to clients.
//   - statusCode: the HTTP status to report, normally the provider's status.
//
// Returns:
//   - *model.ErrorWithStatusCode: the wrapped error, marked as provider-caused.
func UpstreamErrorWrapper(err error, code string, statusCode int) *model.ErrorWithStatusCode {
	wrapped := ErrorWrapper(err, code, statusCode)
	wrapped.FromUpstream = true
	return wrapped
}

// textTokenizer is the exact tokenizer that package openai installs. This package
// cannot import it.
var textTokenizer func(text, modelName string) int

// SetTextTokenizer installs the tokenizer behind CountTokenText. It must be called
// during package initialization only. Parameters: count returns the tokens of a
// text for a model.
func SetTextTokenizer(count func(text, modelName string) int) {
	textTokenizer = count
}

// CountTokenText counts the tokens of a text whose provider reported no count, for
// billing. Parameters: text is the text and modelName selects the tokenizer.
// Returns: the exact count, or about one token for four bytes when no tokenizer is
// installed.
func CountTokenText(text string, modelName string) int {
	if textTokenizer != nil {
		return textTokenizer(text, modelName)
	}
	return len(text) / 4
}

// GetFullRequestURL constructs the full request URL for OpenAI-compatible APIs
func GetFullRequestURL(baseURL string, requestURL string, channelType int) string {
	trimmedBase := adaptor.NormalizeBaseURL(baseURL)
	path := adaptor.NormalizeRequestPath(requestURL)
	exactV1Result := ""
	if channelType == channeltype.OpenAICompatible {
		exactV1Result = "/"
	}

	if adaptor.HasVersionSuffix(trimmedBase) {
		path = adaptor.StripOpenAIV1Prefix(path, exactV1Result)
	}

	return adaptor.JoinBaseURLAndPath(trimmedBase, path)
}

// StreamHandler relays a Chat stream of an OpenAI-compatible provider. The URL parameter
// thinking moves the first <think></think> block of the text into the reasoning content.
// Parameters: c is the request context, resp the answer, promptTokens the admitted prompt and
// modelName the model whose tokenizer applies. Returns: the failure if any, and the usage.
func StreamHandler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	return UnifiedStreamProcessing(c, resp, promptTokens, modelName, isThinkingEnabled(c.Query("thinking")))
}

// StreamHandlerWithThinking is StreamHandler for a provider that always sends its reasoning
// in a <think></think> block. Parameters and returns are the same.
func StreamHandlerWithThinking(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	return UnifiedStreamProcessing(c, resp, promptTokens, modelName, true)
}

// EmbeddingHandler relays the embeddings of an OpenAI-compatible provider unchanged.
// Parameters: c is the request context and resp the answer. Returns: the failure if any, and
// the provider's usage.
func EmbeddingHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	// Named, because decoding errors show the type to the client.
	type embeddingAnswer struct {
		Data  []json.RawMessage `json:"data"` // vectors pass unread, as numbers or base64
		Usage model.Usage       `json:"usage"`
		Error model.Error       `json:"error"`
	}
	var answer embeddingAnswer
	body, failure := readJSONAnswer(c, resp, "unmarshal_embedding_response_failed", &answer)
	if failure != nil {
		return failure, nil
	}
	if failure := statedError(&answer.Error, resp.StatusCode); failure != nil {
		return failure, nil
	}
	if len(answer.Data) == 0 {
		return ErrorWrapper(errors.New("no embedding data in response from upstream"), "no_embedding_data", http.StatusInternalServerError), nil
	}

	c.Data(resp.StatusCode, "application/json", body)

	usage := answer.Usage
	if usage.TotalTokens == 0 && usage.PromptTokens > 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	gmw.GetLogger(c).Debug("finalized usage for embedding (openai-compatible)",
		zap.Int("prompt_tokens", usage.PromptTokens), zap.Int("total_tokens", usage.TotalTokens))
	return nil, &usage
}

// Handler relays a buffered Chat answer of an OpenAI-compatible provider. The URL parameter
// thinking moves the first <think></think> block of a message into its reasoning.
// Parameters: c is the request context, resp the answer, promptTokens the admitted prompt and
// modelName the model whose tokenizer applies. Returns: the failure if any, and the usage,
// which also a failed delivery has.
func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	return handleAnswer(c, resp, promptTokens, modelName, isThinkingEnabled(c.Query("thinking")), "")
}

// HandlerWithThinking is Handler for a provider that always sends its reasoning in a
// <think></think> block. Reasoning in a field of its own stays in reasoning_content unless
// the client asks for another one. Parameters and returns are the same.
func HandlerWithThinking(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	return handleAnswer(c, resp, promptTokens, modelName, true, string(model.ReasoningFormatReasoningContent))
}

// handleAnswer implements Handler. Parameters and returns are the same, with thinkBlocks
// stating whether to look for a <think></think> block and defaultFormat naming the field of
// the provider's reasoning for a client that names none.
func handleAnswer(c *gin.Context, resp *http.Response, promptTokens int, modelName string, thinkBlocks bool, defaultFormat string) (*model.ErrorWithStatusCode, *model.Usage) {
	var answer SlimTextResponse
	if _, failure := readJSONAnswer(c, resp, "unmarshal_response_body_failed", &answer); failure != nil {
		return failure, nil
	}
	if failure := statedError(answer.Error, resp.StatusCode); failure != nil {
		return failure, nil
	}
	if len(answer.Choices) == 0 {
		return ErrorWrapper(errors.New("no choices in response from upstream"), "no_choices_in_response", http.StatusInternalServerError), nil
	}

	var visible VisibleOutput
	if answer.Usage.CompletionTokens == 0 {
		visible = originalVisibleOutput(answer.Choices, modelName)
	}
	reasoningFormat := c.Query("reasoning_format")
	for i := range answer.Choices {
		message := &answer.Choices[i].Message
		if reasoning := takeReasoning(message); reasoning != "" {
			message.SetReasoningContent(cmp.Or(reasoningFormat, defaultFormat), reasoning)
		}
		toolnamesafe.RestoreToolCallNames(c, message.ToolCalls)
		if !thinkBlocks {
			continue
		}
		if thinking, text := ExtractThinkingContent(message.StringContent()); thinking != "" {
			message.SetReasoningContent(reasoningFormat, thinking)
			message.Content = text
		}
	}

	// The client and the ledger see the same finalized usage.
	answer.Usage = CompleteUsage(gmw.GetLogger(c), answer.Usage, promptTokens, visible, modelName)
	usage := answer.Usage
	stored, _ := c.Get(ctxkey.ResponseRewriteHandler)
	if rewrite, ok := stored.(func(*gin.Context, int, *SlimTextResponse) error); ok {
		if err := rewrite(c, resp.StatusCode, &answer); err != nil {
			// The provider receipt was accepted before the local rewrite or
			// delivery failed: keep it so settlement bills the measured usage.
			return ErrorWrapper(err, "response_rewrite_failed", http.StatusInternalServerError), &usage
		}
		return nil, &usage
	}
	c.JSON(resp.StatusCode, answer)
	return nil, &usage
}

// takeReasoning returns the first reasoning text of a message and removes it from its field.
// Parameter message is changed in place.
func takeReasoning(message *model.Message) string {
	for _, field := range []**string{&message.ReasoningContent, &message.Reasoning, &message.Thinking} {
		if *field != nil && **field != "" {
			reasoning := **field
			*field = nil
			return reasoning
		}
	}
	return ""
}

// isThinkingEnabled reports whether the value of the URL parameter thinking is true: "1",
// "true", "yes" or "on" in any case.
func isThinkingEnabled(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
