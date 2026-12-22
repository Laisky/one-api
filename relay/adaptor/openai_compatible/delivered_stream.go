package openai_compatible

import (
	"strings"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

const (
	// deliveredStreamKey holds the deliveredStream of the current attempt.
	deliveredStreamKey = "one_api.delivered_stream"
	// deliveredStreamTextCap bounds the text kept for a count. Longer output is
	// counted in parts of this size.
	deliveredStreamTextCap = 1 << 20
)

// deliveredStream remembers the output that an adaptor with its own stream format
// rendered through RenderStreamChunkWithBridge. Such a provider reports its usage in
// the last event, so a stream that breaks, or that never reports, would otherwise be
// settled without the text the client already has.
type deliveredStream struct {
	text strings.Builder
	// tokens counts the text that was removed from the buffer.
	tokens int
	// reasoning states whether the output showed reasoning.
	reasoning bool
	// usage is what FinalizeStreamWithBridge received, for a handler that fails
	// after the end of its stream and returns no usage.
	usage    *model.Usage
	finished bool
}

// chatDeltas is a chat chunk of any adaptor package whose messages can be read.
type chatDeltas interface {
	EachDelta(visit func(delta *model.Message))
}

// EachDelta calls visit with the message of every choice. Parameters: visit must not
// keep the pointer.
func (r *ChatCompletionsStreamResponse) EachDelta(visit func(delta *model.Message)) {
	if r == nil {
		return
	}
	for i := range r.Choices {
		visit(&r.Choices[i].Delta)
	}
}

// recordDelivered adds the output of a chunk to the delivered stream. Parameters: c is
// the request context and chunk the rendered value; a chunk that carries no readable
// messages, such as a provider's encoded final event, adds nothing.
func recordDelivered(c *gin.Context, chunk any) {
	deltas, ok := chunk.(chatDeltas)
	if !ok || c == nil {
		return
	}
	stream := deliveredStreamOf(c)
	if stream == nil || stream.finished {
		stream = &deliveredStream{}
		c.Set(deliveredStreamKey, stream)
	}
	deltas.EachDelta(func(delta *model.Message) {
		text, reasoning := delta.GeneratedText()
		stream.reasoning = stream.reasoning || reasoning
		if stream.text.Len()+len(text) > deliveredStreamTextCap {
			modelName, _ := deliveredRequest(c)
			stream.tokens = stream.count(modelName)
			stream.text.Reset()
		}
		stream.text.WriteString(text)
	})
}

// deliveredStreamOf returns the delivered stream of the current attempt. Parameters:
// c is the request context. Returns: nil when no chunk was rendered.
func deliveredStreamOf(c *gin.Context) *deliveredStream {
	if c == nil {
		return nil
	}
	value, _ := c.Get(deliveredStreamKey)
	stream, _ := value.(*deliveredStream)
	return stream
}

// deliveredRequest returns the priced model and the admitted prompt of the request.
// Parameters: c is the request context. Returns: zero values without request metadata.
func deliveredRequest(c *gin.Context) (modelName string, promptTokens int) {
	value, _ := c.Get(ctxkey.Meta)
	if request, ok := value.(*meta.Meta); ok && request != nil {
		return request.ActualModelName, request.PromptTokens
	}
	return "", 0
}

// count returns the tokens of everything delivered so far. Parameters: modelName
// selects the tokenizer.
func (s *deliveredStream) count(modelName string) int {
	return s.tokens + CountTokenText(s.text.String(), modelName)
}

// CompleteDeliveredUsage finishes the usage of a stream that an adaptor rendered
// through RenderStreamChunkWithBridge; other answers are not touched. A count that the
// provider reported is kept. Output that it did not report is counted from everything
// the stream delivered: text, refusals, reasoning and tool calls; the usage is then
// labeled as an estimate. An adaptor's own estimate is raised to the delivered output.
// A stream that delivered nothing is left to the caller. A controller calls it once
// for each provider answer. Parameters: c is the request context and usage what the
// adaptor returned, completed in place, or nil. Returns: usage, or a new one when it
// was nil and output was delivered.
func CompleteDeliveredUsage(c *gin.Context, usage *model.Usage) *model.Usage {
	stream := deliveredStreamOf(c)
	if stream == nil {
		return usage
	}
	c.Set(deliveredStreamKey, nil)
	return stream.complete(c, usage)
}

// complete applies the rule of CompleteDeliveredUsage. Parameters: c is the request
// context and usage the adaptor's usage or nil. Returns: the finished usage.
func (s *deliveredStream) complete(c *gin.Context, usage *model.Usage) *model.Usage {
	if usage == nil && s.usage != nil && (s.tokens > 0 || s.text.Len() > 0 || (s.usage.BillingEstimateReason == "" && s.usage.PromptTokens+s.usage.CompletionTokens > 0)) {
		// An estimate of a stream that delivered nothing is no evidence of paid work:
		// the handler returned no usage because the provider refused the request.
		reported := *s.usage
		usage = &reported
	}
	if usage != nil && usage.CompletionTokens > 0 && usage.BillingEstimateReason == "" {
		return usage
	}
	modelName, promptTokens := deliveredRequest(c)
	tokens := 0
	if modelName != "" {
		tokens = s.count(modelName)
	}
	if tokens == 0 {
		return usage
	}
	if usage == nil {
		usage = &model.Usage{}
	}
	switch {
	case usage.BillingEstimateReason == "":
		*usage = CompleteUsage(gmw.GetLogger(c), *usage, promptTokens, VisibleOutput{Tokens: tokens, Reasoning: s.reasoning}, modelName)
	case usage.CompletionTokens < tokens:
		usage.TotalTokens += tokens - usage.CompletionTokens
		usage.CompletionTokens = tokens
		usage.OutputEstimate = model.LocalOutputEstimate(s.reasoning)
	}
	return usage
}

// finishDelivered completes the usage of a stream before its last events are written,
// so that the client sees what is charged. Parameters: c is the request context and
// usage the adaptor's usage or nil. Returns: the usage to show.
func finishDelivered(c *gin.Context, usage *model.Usage) *model.Usage {
	stream := deliveredStreamOf(c)
	if stream == nil {
		return usage
	}
	usage = stream.complete(c, usage)
	stream.usage, stream.finished = usage, true
	return usage
}
