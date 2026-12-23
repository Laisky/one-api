package openai_compatible

import (
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/relay/model"
)

// DefaultBuilderCapacity is the initial capacity of the builders that collect a streamed
// answer, enough for a typical one.
const DefaultBuilderCapacity = 4096

// StreamingContext accumulates what a Chat stream delivered: the text that prices an answer
// without a receipt, and the provider's usage. It is not safe for concurrent use.
type StreamingContext struct {
	responseTextBuilder strings.Builder
	toolArgsTextBuilder strings.Builder
	// reasoningText accumulates the reasoning fields, which cost output tokens too.
	reasoningText     strings.Builder
	usage             *model.Usage
	thinkingProcessor *ThinkingProcessor
	chunksProcessed   int
	doneRendered      bool
	logger            *log.LoggerT
}

// NewStreamingContext returns the state of a new stream. Parameters: logger must not be nil,
// and enableThinking moves the first <think></think> block of the text into the reasoning
// content.
func NewStreamingContext(logger *log.LoggerT, enableThinking bool) *StreamingContext {
	ctx := &StreamingContext{logger: logger}
	ctx.responseTextBuilder.Grow(DefaultBuilderCapacity)
	ctx.toolArgsTextBuilder.Grow(DefaultBuilderCapacity)
	if enableThinking {
		ctx.thinkingProcessor = &ThinkingProcessor{}
	}
	return ctx
}

// ProcessStreamChunk accumulates the original text, reasoning, tool calls and usage of a
// chunk. Parameters: chunk is changed in place when thinking extraction is enabled.
func (sc *StreamingContext) ProcessStreamChunk(chunk *ChatCompletionsStreamResponse) {
	for i := range chunk.Choices {
		delta := &chunk.Choices[i].Delta
		text := delta.StringContent()
		sc.responseTextBuilder.WriteString(text)
		sc.reasoningText.WriteString(delta.ReasoningText())
		sc.responseTextBuilder.WriteString(string(delta.Refusal))
		if sc.thinkingProcessor != nil && text != "" {
			if content, reasoning, modified := sc.thinkingProcessor.ProcessThinkingContent(text); modified {
				delta.Content = content
				if reasoning != nil {
					delta.ReasoningContent = reasoning
				}
			}
		}
		for _, call := range delta.ToolCalls {
			sc.toolArgsTextBuilder.WriteString(call.CallText())
		}
	}
	if chunk.Usage != nil {
		sc.usage = chunk.Usage
	}
	sc.chunksProcessed++
}

// CalculateUsage completes the provider's usage with a local count of whatever counter is
// missing (CompleteUsage), and keeps the result. Parameters: promptTokens is the admitted
// prompt and modelName selects the tokenizer. Returns: the usage, never nil.
func (sc *StreamingContext) CalculateUsage(promptTokens int, modelName string) *model.Usage {
	responseText := sc.responseTextBuilder.String()
	reported := model.Usage{}
	if sc.usage != nil {
		reported = *sc.usage
	}
	visible := VisibleOutput{Reasoning: sc.reasoningText.Len() > 0 || strings.Contains(responseText, "<think>")}
	if reported.CompletionTokens == 0 {
		visible.Tokens = CountTokenText(responseText, modelName) + CountTokenText(sc.toolArgsTextBuilder.String(), modelName) +
			CountTokenText(sc.reasoningText.String(), modelName)
	}
	usage := CompleteUsage(sc.logger, reported, promptTokens, visible, modelName)
	if usage.BillingEstimateReason != "" {
		usage.BillingEstimateReason = "stream_usage_missing_counters"
	}
	sc.usage = &usage
	return sc.usage
}

// ValidateStreamCompletion reports whether the provider sent any chunk. Parameters: modelName
// and contentType describe the answer in the log. Returns: the error for an empty stream, and
// false with it.
func (sc *StreamingContext) ValidateStreamCompletion(modelName string, contentType string) (*model.ErrorWithStatusCode, bool) {
	if sc.chunksProcessed == 0 && sc.responseTextBuilder.Len() == 0 {
		sc.logger.Error("stream processing completed but no chunks were processed",
			zap.String("model", modelName),
			zap.String("content_type", contentType))
		return ErrorWrapper(errors.Errorf("no streaming data received from upstream"),
			"empty_stream_response", http.StatusInternalServerError), false
	}
	return nil, true
}

// interruptedUsage returns the usage of a stream that ended without a receipt for
// all of its output. Whatever arrived is paid work, so it is never dropped.
// Parameters: complete states whether the last receipt covers everything received,
// promptTokens is the admitted prompt and modelName selects the tokenizer. Returns:
// the measured receipt, a labeled estimate, or nil when nothing was received.
func (sc *StreamingContext) interruptedUsage(complete bool, promptTokens int, modelName string) *model.Usage {
	if sc.chunksProcessed == 0 || (complete && sc.usage != nil) {
		return sc.usage
	}
	usage := sc.CalculateUsage(promptTokens, modelName)
	if usage.BillingEstimateReason == "" {
		usage.BillingEstimateReason = "stream_usage_missing_counters"
	}
	return usage
}
