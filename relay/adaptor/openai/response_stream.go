package openai

import (
	"encoding/json"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/render"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/streaming"
)

// ResponseAPIStreamHandler relays a Responses stream to a client that did not ask in that
// format: as Chat Completions chunks, or through the stream bridge of the request.
// Parameters: c is the request context, resp the provider's answer; the relay mode is not
// used. Returns: the error if any, the text of the answer, and the provider's receipt or nil.
func ResponseAPIStreamHandler(c *gin.Context, resp *http.Response, _ int) (apiErr *model.ErrorWithStatusCode, responseText string, usage *model.Usage) {
	stream := openResponseEvents(c, resp)
	stream.generated.withoutCalls = true
	var forwarded responseStreamText
	var sources responseStreamAnnotations
	toolCalls := newResponseStreamToolCalls(func(name string) string { return toolnamesafe.RestoreToolName(c, name) })
	toolCalls.ranByProvider = providerRunCalls(c)
	answered := func() string {
		if usage == nil || usage.CompletionTokens == 0 {
			// Without a receipt the returned text prices the output, so it holds every
			// generated part once: also the reasoning, refusals and MCP calls.
			return stream.generated.text(toolCalls.text())
		}
		return forwarded.content.all.String() + toolCalls.text()
	}
	defer func() {
		stream.finish(&apiErr)
		responseText = answered()
	}()
	// bridge renders the chunks in the format of a client that did not ask in Chat.
	bridge := openai_compatible.StreamRewriterFromContext(c)

	// completed records the provider's end of the answer. A Responses stream has no [DONE]
	// of its own; its terminal event ends the converted stream.
	completed := false
	var failure *model.Error
	// identity carries the response id/created/model from response.created to
	// delta chunks, whose stream events have no response object.
	var identity chatStreamIdentity
	for stream.next() {
		if stream.data == done {
			completed = completed || failure == nil // else the provider ended its error report
			break
		}
		event := stream.parse()
		if event == nil {
			continue
		}
		// A terminal event repeats the whole answer and ends the Chat stream.
		terminal := event.kind == "response.completed" || event.kind == "response.incomplete"
		completed = completed || terminal
		if event.content.Error != nil {
			failure = event.content.Error
		} else if event.kind == "error" {
			failure = &model.Error{}
			if err := json.Unmarshal([]byte(stream.data), failure); err != nil {
				failure = nil // the stream still ends without an answer
			}
		}

		// The tool calls come from the tracker, which knows what the client already has.
		chunk := ConvertResponseAPIStreamToChatCompletion(event.content)
		identity.observe(event.content)
		identity.stamp(chunk)
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		choice := &chunk.Choices[0]
		var text responseAnswerText
		if terminal || event.snapshot {
			choice.Delta.ToolCalls = toolCalls.observeResponse(event.content, terminal)
			text = forwarded.answer(stream.itemNames(event.content.Output), event.content.Output)
		} else {
			choice.Delta.ToolCalls = toolCalls.observe(event.typed)
			text = forwarded.event(event.item, event.kind, event.content.Output)
		}
		text.fill(&choice.Delta)
		if sources.observe(event.kind, event.content.Output); terminal {
			choice.Delta.Annotations = sources.final(event.content.Output)
		}

		choice.FinishReason = nil
		if terminal {
			status := event.content.Status
			if event.kind == "response.incomplete" {
				status = "incomplete"
			}
			reason := chatFinishReason(status, event.content.IncompleteDetails, toolCalls.emitted > 0, toolCalls.cutOff())
			choice.FinishReason = &reason
		} else if text.empty() && len(choice.Delta.ToolCalls) == 0 {
			continue // the event has nothing for a Chat client
		}
		if stream.delivered > 0 {
			// Clients concatenate the fields of all deltas, so the role is sent once.
			choice.Delta.Role = ""
			if text.content == "" {
				choice.Delta.Content = nil
			}
		}

		if bridge == nil {
			if err := render.ObjectData(c, chunk); err != nil {
				stream.lg.Error("error marshalling stream chunk", zap.Error(err))
				continue
			}
		} else if stream.err = openai_compatible.RenderStreamChunkWithBridge(c, chunk); stream.err != nil {
			break
		}
		stream.sent()
	}

	switch {
	case stream.err != nil && errors.Is(stream.err, streaming.ErrQuotaExceeded):
		return ErrorWrapper(stream.err, "insufficient_user_quota", http.StatusForbidden), "", usage
	case stream.err != nil:
		return stream.interruption(), "", usage
	case !completed && stream.writer.err != nil:
		return nil, "", usage // finish reports the failed write
	case !completed:
		return unfinishedResponse(failure), "", usage
	case bridge != nil:
		apiErr = finishBridgedStream(c, &usage, answered)
		return apiErr, "", usage
	}
	// A Chat stream always ends with [DONE]. It is sent only for a completed answer, so that
	// the client does not take an interrupted one for a whole one.
	render.Done(c)
	stream.lg.Debug("completed response api converted stream forwarding", zap.Int("forwarded_chunks", stream.delivered))
	return nil, "", usage
}

// unfinishedResponse returns the failure of a Responses stream without a completed answer.
// Parameters: failure is the error that the provider reported, or nil. Returns: the error
// that the controller tells the client.
func unfinishedResponse(failure *model.Error) *model.ErrorWithStatusCode {
	if failure == nil {
		return openai_compatible.UnfinishedAnswer(nil)
	}
	reported := &model.ErrorWithStatusCode{Error: *failure, StatusCode: http.StatusBadGateway}
	reported.FromUpstream = true
	return reported
}

// finishBridgedStream ends a finished stream whose chunks a bridge rendered for a client of
// another format. Parameters: c is the request context and usage what the provider
// reported, which is completed from the text of answered. Returns: a write error or nil.
func finishBridgedStream(c *gin.Context, usage **model.Usage, answered func() string) *model.ErrorWithStatusCode {
	*usage = CompleteStreamUsage(c, *usage, answered(), metalib.GetByContext(c))
	if err := openai_compatible.FinalizeStreamWithBridgeChecked(c, *usage); err != nil {
		return ErrorWrapper(err, "write_stream_failed", http.StatusInternalServerError)
	}
	return nil
}
