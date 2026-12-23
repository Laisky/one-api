package converse

import (
	"context"
	"io"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/aws/internal/streamusage"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// chatStream turns the events of one ConverseStream call into Chat chunks.
type chatStream struct {
	c        *gin.Context
	family   *Family
	observer *streamusage.Observer
	usage    relaymodel.Usage
	// id stays empty until the message starts.
	id      string
	created int64
	// toolBlocks are the content blocks whose tool call was announced to the client.
	toolBlocks map[int32]bool
	// finish is the finish reason, valid once stopped. measured tells that the receipt
	// arrived and finished that the last chunk was sent.
	finish                      *string
	stopped, measured, finished bool
}

// stream makes the provider call of the converted request and forwards the answer.
// Parameters: c is the request context and client the Bedrock client. Returns: the
// billable usage, also of a broken stream, and the failure, if any.
func (f *Family) stream(c *gin.Context, client *bedrockruntime.Client) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	s := &chatStream{c: c, family: f, created: helper.GetTimestamp(), toolBlocks: map[int32]bool{}}
	input, err := f.input(c, client.Options().Region, true)
	if err != nil {
		return nil, utils.WrapErr(err)
	}
	utils.MarkInvocation(c)
	output, err := client.ConverseStream(gmw.Ctx(c), &bedrockruntime.ConverseStreamInput{
		ModelId:                      input.ModelId,
		Messages:                     input.Messages,
		System:                       input.System,
		InferenceConfig:              input.InferenceConfig,
		ToolConfig:                   input.ToolConfig,
		AdditionalModelRequestFields: input.AdditionalModelRequestFields,
	}, utils.NoInferenceRetry)
	if err != nil {
		return nil, utils.InvocationError(c, errors.Wrap(err, "ConverseStream"))
	}
	events := output.GetStream()
	defer events.Close()

	common.SetEventStreamHeaders(c)
	s.observer = streamusage.New(c, &s.usage)
	ctx, clientClosed := gmw.Ctx(c), c.Writer.CloseNotify()
	disconnected := c.Stream(func(io.Writer) bool {
		select {
		case <-ctx.Done():
			s.observer.Fail(ctx.Err())
			return false
		case <-clientClosed:
			s.observer.Fail(context.Canceled)
			return false
		case event, ok := <-events.Events():
			if ok {
				return s.consume(event)
			}
		}
		s.observer.Fail(events.Err())
		if s.observer.Complete() && s.sendFinal() {
			openai_compatible.FinalizeStreamWithBridge(c, &s.usage)
		}
		return false
	})
	failure, usage := s.observer.Finish(disconnected, events.Err())
	return usage, failure
}

// consume handles one event. Parameters: event is the next event of the stream. Returns:
// false to stop reading, after a failure that the observer keeps.
func (s *chatStream) consume(event types.ConverseStreamOutput) bool {
	switch event := event.(type) {
	case *types.ConverseStreamOutputMemberMessageStart:
		s.id = tracing.GenerateChatCompletionIDFromContext(s.c)
	case *types.ConverseStreamOutputMemberContentBlockStart:
		start, ok := event.Value.Start.(*types.ContentBlockStartMemberToolUse)
		index := event.Value.ContentBlockIndex
		if !ok || index == nil || s.family.tools != fullTools || start.Value.ToolUseId == nil || start.Value.Name == nil {
			return true
		}
		s.toolBlocks[*index] = true
		return s.sendDelta(relaymodel.Message{ToolCalls: []relaymodel.Tool{{Id: *start.Value.ToolUseId, Type: "function",
			Function: &relaymodel.Function{Name: *start.Value.Name}, Index: aws.Int(int(*index))}}})
	case *types.ConverseStreamOutputMemberContentBlockDelta:
		return s.consumeDelta(event.Value)
	case *types.ConverseStreamOutputMemberMessageStop:
		s.observer.RecordStop()
		s.finish, s.stopped = s.family.finishReason(event.Value.StopReason), true
		return s.sendFinal()
	case *types.ConverseStreamOutputMemberMetadata:
		if !s.observer.RecordMetadata(event.Value.Usage) {
			return false
		}
		s.measured = true
		return s.sendFinal()
	}
	return true
}

// consumeDelta forwards a piece of text, reasoning or tool arguments. Parameters: event
// is the delta event. Returns: false to stop reading.
func (s *chatStream) consumeDelta(event types.ContentBlockDeltaEvent) bool {
	switch delta := event.Delta.(type) {
	case *types.ContentBlockDeltaMemberText:
		if delta.Value != "" {
			return s.sendDelta(relaymodel.Message{Content: delta.Value})
		}
	case *types.ContentBlockDeltaMemberReasoningContent:
		if text, ok := delta.Value.(*types.ReasoningContentBlockDeltaMemberText); ok && text.Value != "" && s.family.streamsReasoning {
			return s.sendDelta(relaymodel.Message{ReasoningContent: &text.Value})
		}
	case *types.ContentBlockDeltaMemberToolUse:
		if index := event.ContentBlockIndex; index != nil && delta.Value.Input != nil && s.toolBlocks[*index] {
			return s.sendDelta(relaymodel.Message{ToolCalls: []relaymodel.Tool{{
				Index: aws.Int(int(*index)), Function: &relaymodel.Function{Arguments: *delta.Value.Input}}}})
		}
	}
	return true
}

// sendDelta sends a piece of the answer. Parameters: delta is the message without its
// role. Returns: false when that failed.
func (s *chatStream) sendDelta(delta relaymodel.Message) bool {
	delta.Role = "assistant"
	return s.send(openai.ChatCompletionsStreamResponseChoice{Delta: delta}, nil)
}

// sendFinal sends the chunk with finish reason and usage once both are known, whichever
// came first. Returns: false when sending failed.
func (s *chatStream) sendFinal() bool {
	if s.finished || s.id == "" || !s.stopped || !s.measured {
		return true
	}
	s.finished = s.send(openai.ChatCompletionsStreamResponseChoice{FinishReason: s.finish}, new(s.usage))
	return s.finished
}

// send writes one chunk. Parameters: choice is its only choice and usage the usage
// member, nil to leave it out. Returns: false when that failed; the observer keeps the
// failure.
func (s *chatStream) send(choice openai.ChatCompletionsStreamResponseChoice, usage *relaymodel.Usage) bool {
	err := s.observer.Render(s.c, &openai.ChatCompletionsStreamResponse{
		Id:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.c.GetString(ctxkey.RequestModel),
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
		Usage:   usage,
	})
	if err != nil && s.family.receiptOnly {
		gmw.GetLogger(s.c).Error("error rendering stream response", zap.Error(err))
	}
	return err == nil
}
