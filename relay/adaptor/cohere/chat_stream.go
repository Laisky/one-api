package cohere

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// chatEvent is one event of a v2 chat stream. Schema:
// https://docs.cohere.com/v2/docs/streaming (read on 2026-12-22). The message has a
// different form in each event type, so it is decoded by type.
type chatEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta struct {
		Message      json.RawMessage `json:"message"`
		FinishReason string          `json:"finish_reason"`
		Error        string          `json:"error"`
		Usage        *chatUsage      `json:"usage"`
	} `json:"delta"`
}

// chatEventMessage is the message of a delta event: one content part, a piece of the
// tool plan, or one tool call.
type chatEventMessage struct {
	Content  chatContent  `json:"content"`
	ToolPlan string       `json:"tool_plan"`
	ToolCall ChatToolCall `json:"tool_calls"`
}

// chatChunk is a rendered Chat chunk. It is a type of its own without methods, so that
// shared code which completes the usage of a stream from its chunks leaves it alone:
// this package settles every stream itself, and a billed count of zero is exact.
type chatChunk openai.ChatCompletionsStreamResponse

// chatStream converts one v2 stream into Chat chunks and remembers what it showed.
type chatStream struct {
	c       *gin.Context
	id      string
	created int64
	// delivered states whether a chunk was rendered, and writeFailed whether the client
	// is gone. The rest of the stream is then read for its receipt only.
	delivered, writeFailed bool
	// calls maps the event index of a tool call, which is shared with the content
	// parts, to its position among the calls.
	calls map[int]*streamedCall
	// shown is the text, reasoning and tool arguments of the answer.
	shown     strings.Builder
	reasoning bool
	// ended states that the provider sent its last event, with finish, failure and usage.
	ended           bool
	finish, failure string
	usage           *chatUsage
}

// streamedCall is the state of one tool call.
type streamedCall struct {
	position     int
	hasArguments bool
}

// StreamHandler renders a v2 chat stream as Chat chunks. Parameters: c is the request
// context, resp the provider response, promptTokens the admitted prompt and modelName
// the model for an estimate. Returns: an error or nil, and the usage to charge. A
// stream that breaks is charged for what it delivered.
func StreamHandler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	common.SetEventStreamHeaders(c)
	stream := &chatStream{c: c, id: tracing.GenerateChatCompletionID(c), created: helper.GetTimestamp(), calls: map[int]*streamedCall{}}
	readErr := stream.read(resp.Body)
	if readErr != nil {
		lg.Error("error reading Cohere stream", zap.Error(readErr))
	}
	closeErr := resp.Body.Close()

	usage := stream.usage.settle(c, stream.shown.String(), stream.reasoning, promptTokens, modelName)
	failed := stream.finish == finishError
	if failed && !stream.delivered {
		// The client has nothing yet, so it can still get a proper error.
		if exact, stated := stream.usage.usage(); !stated || exact.PromptTokens+exact.CompletionTokens == 0 {
			usage = nil
		}
		return failedGeneration(stream.failure), usage
	}
	if readErr != nil || !stream.ended || failed {
		// Report it so that a Claude or Responses client never sees it as complete.
		if failed {
			lg.Warn("Cohere failed while it generated the answer", zap.String("detail", stream.failure))
		}
		openai_compatible.MarkStreamInterrupted(c)
	}
	openai_compatible.FinalizeStreamWithBridge(c, usage)
	if closeErr != nil {
		failure := openai.ErrorWrapper(errors.WithStack(closeErr), "close_response_body_failed", http.StatusInternalServerError)
		if stream.shown.Len() == 0 && !stream.ended {
			return failure, nil
		}
		return failure, usage
	}
	return nil, usage
}

// read consumes the events of the stream. Parameters: body is the provider response.
// Returns: the transport error that interrupted it, or nil at its end.
func (s *chatStream) read(body io.Reader) error {
	lg := gmw.GetLogger(s.c)
	reader := commonsse.NewLineReader(body, commonsse.DefaultLineBufferSize)
	for {
		line, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errors.Wrap(err, "read Cohere stream")
		}
		if line.Kind != commonsse.LineKindData && !line.Oversized {
			continue // the event name is repeated in the data
		}
		var event chatEvent
		if line.Oversized {
			err = json.NewDecoder(line.Large).Decode(&event)
		} else {
			payload := strings.TrimSpace(strings.TrimPrefix(line.Text(), "data:"))
			if payload == "" || payload == "[DONE]" {
				continue
			}
			err = json.Unmarshal([]byte(payload), &event)
		}
		if err != nil {
			lg.Error("error unmarshalling Cohere stream event", zap.Error(err))
			continue
		}
		if err := s.handle(&event); err != nil {
			lg.Error("error handling Cohere stream event", zap.String("event", event.Type), zap.Error(err))
		}
	}
}

// handle converts one event. Parameters: event is the decoded event. Returns: a
// wrapped error for a message that cannot be read or a chunk that cannot be written.
func (s *chatStream) handle(event *chatEvent) error {
	var message chatEventMessage
	switch event.Type {
	case "content-start", "content-delta", "tool-plan-delta", "tool-call-start", "tool-call-delta":
		if err := json.Unmarshal(event.Delta.Message, &message); err != nil {
			return errors.Wrap(err, "decode message delta")
		}
	}
	switch event.Type {
	case "content-start", "content-delta":
		if err := s.think(message.Content.Thinking); err != nil {
			return err
		}
		if message.Content.Text == "" {
			return nil
		}
		s.shown.WriteString(message.Content.Text)
		return s.render(model.Message{Content: message.Content.Text}, nil)
	case "tool-plan-delta":
		return s.think(message.ToolPlan)
	case "tool-call-start":
		call := &streamedCall{position: len(s.calls)}
		s.calls[event.Index] = call
		s.shown.WriteString(message.ToolCall.Function.Name)
		return s.callDelta(call, model.Tool{Id: message.ToolCall.ID, Type: "function",
			Function: &model.Function{Name: message.ToolCall.Function.Name, Arguments: message.ToolCall.Function.Arguments}})
	case "tool-call-delta":
		call := s.calls[event.Index]
		if call == nil || message.ToolCall.Function.Arguments == "" {
			return nil
		}
		return s.callDelta(call, model.Tool{Function: &model.Function{Arguments: message.ToolCall.Function.Arguments}})
	case "tool-call-end":
		if call := s.calls[event.Index]; call != nil && !call.hasArguments {
			return s.callDelta(call, model.Tool{Function: &model.Function{Arguments: "{}"}})
		}
	case "message-end":
		s.ended, s.usage = true, event.Delta.Usage
		s.finish, s.failure = event.Delta.FinishReason, event.Delta.Error
		if s.finish == finishError {
			return nil
		}
		reason := chatFinishReason(s.finish)
		return s.render(model.Message{}, &reason)
	}
	return nil
}

// think renders a piece of the model's reasoning. Parameters: text may be empty.
// Returns: a wrapped write error.
func (s *chatStream) think(text string) error {
	if text == "" {
		return nil
	}
	s.shown.WriteString(text)
	s.reasoning = true
	var delta model.Message
	delta.SetReasoningContent(s.c.Query("reasoning_format"), text)
	return s.render(delta, nil)
}

// callDelta renders a piece of a tool call. Parameters: call is its state and piece
// the Chat form of the piece. Returns: a wrapped write error.
func (s *chatStream) callDelta(call *streamedCall, piece model.Tool) error {
	arguments, _ := piece.Function.Arguments.(string)
	call.hasArguments = call.hasArguments || arguments != ""
	s.shown.WriteString(arguments)
	position := call.position
	piece.Index = &position
	calls := []model.Tool{piece}
	toolnamesafe.RestoreToolCallNames(s.c, calls)
	return s.render(model.Message{ToolCalls: calls}, nil)
}

// render sends one Chat chunk. After a failed write the client is gone, and nothing
// more is sent. Parameters: delta is the message piece and finish the finish reason of
// the last chunk. Returns: a wrapped write error, once.
func (s *chatStream) render(delta model.Message, finish *string) error {
	if s.writeFailed {
		return nil
	}
	if !s.delivered {
		delta.Role = "assistant"
	}
	s.delivered = true
	err := openai_compatible.RenderStreamChunkWithBridge(s.c, &chatChunk{
		Id: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.c.GetString(ctxkey.RequestModel),
		Choices: []openai.ChatCompletionsStreamResponseChoice{{Delta: delta, FinishReason: finish}},
	})
	s.writeFailed = err != nil
	return errors.Wrap(err, "render Cohere stream chunk")
}
