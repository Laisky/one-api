package openai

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
	"github.com/Laisky/one-api/common/render"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/streaming"
)

// ResponseAPIStreamHandler processes streaming responses from Response API format and converts them back to ChatCompletion format
// This function follows the same pattern as StreamHandler but handles Response API streaming responses
// Returns error (if any), accumulated response text, and token usage information
func ResponseAPIStreamHandler(c *gin.Context, resp *http.Response, relayMode int) (apiErr *model.ErrorWithStatusCode, responseText string, usage *model.Usage) {
	lg := gmw.GetLogger(c)
	// Initialize accumulators for the response
	var items responseStreamItems
	var forwarded responseStreamText
	var sources responseStreamAnnotations
	generated := responseGeneratedText{withoutCalls: true}
	var lastUsage *ResponseAPIUsage
	webSearchSeen := make(map[string]struct{})
	webSearchCount := 0
	lifecycle := beginResponseStream(c, resp)
	toolCalls := newResponseStreamToolCalls(func(name string) string { return toolnamesafe.RestoreToolName(c, name) })
	toolCalls.ranByProvider = providerRunCalls(c)
	answered := func() string {
		if usage == nil || usage.CompletionTokens == 0 {
			// Without a receipt the returned text prices the output, so it holds every
			// generated part once: also the reasoning, refusals and MCP calls.
			return generated.text(toolCalls.text())
		}
		return forwarded.content.all.String() + toolCalls.text()
	}
	// bridge renders the chunks in the format of a client that did not ask in Chat.
	bridge := openai_compatible.StreamRewriterFromContext(c)
	var failure *model.Error
	defer func() {
		if derived, fallback := deriveWebSearchInvocationCount(webSearchCount, lastUsage); fallback {
			webSearchCount = derived
		}
		if webSearchCount > 0 {
			recordWebSearchInvocationCount(c, webSearchCount)
		}
		lifecycle.finish(c, &apiErr)
		if lifecycle.gap || !lifecycle.terminalReceipt {
			c.Set(responseStreamEstimateKey, "response_stream_incomplete_or_missing_receipt")
		}
		responseText = answered()
	}()
	flushSupported := false
	if _, ok := any(c.Writer).(http.Flusher); ok {
		flushSupported = true
	}

	lineReader := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)

	// Set response headers for SSE
	common.SetEventStreamHeaders(c)

	// Wrap the reader with heartbeats to prevent reverse-proxy timeouts (e.g. Cloudflare 524).
	hbr := render.NewHeartbeatLineReader(c, lineReader, render.DefaultHeartbeatInterval)
	defer hbr.Close()

	lg.Debug("forwarding response api converted stream to client",
		zap.Int("relay_mode", relayMode),
		zap.Bool("flush_supported", flushSupported),
	)

	doneRendered := false
	// terminalCompleted records a Responses terminal success event. Responses
	// streams carry no [DONE] sentinel, so it is the completion signal for the
	// converted Chat Completions stream.
	terminalCompleted := false
	// identity carries the response id/created/model from response.created to
	// delta chunks, whose stream events have no response object.
	var identity chatStreamIdentity
	forwardedChunks := 0
	var streamErr error

	// Process each line from the stream
	for {
		if lifecycle.writer.err != nil {
			streamErr = lifecycle.writer.err
			break
		}
		line, err := hbr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			streamErr = err
			break
		}

		line, err = boundedResponseStreamLine(line)
		if err != nil {
			lifecycle.gap = true
			streamErr = err
			break
		}

		data := openai_compatible.NormalizeDataLine(line.Text())

		lg.Debug("receive stream event", zap.String("event", data))

		if !strings.HasPrefix(data, dataPrefix) {
			continue
		}
		data = data[dataPrefixLength:]

		if data == done {
			if failure != nil {
				break // the provider ended its error report, not an answer
			}
			if bridge != nil {
				terminalCompleted = true
			} else if !doneRendered {
				render.Done(c)
				doneRendered = true
			}
			break
		}

		// Parse the Response API streaming chunk using flexible parsing
		fullResponse, streamEvent, err := ParseResponseAPIStreamEvent([]byte(data))
		if err != nil {
			// Log the error with more context but continue processing
			lg.Debug("skipping unparseable stream chunk", zap.String("chunk", data), zap.Error(err))
			continue
		}

		// Handle full response events (like response.completed)
		var responseAPIChunk ResponseAPIResponse
		if fullResponse != nil {
			responseAPIChunk = *fullResponse
		} else if streamEvent != nil {
			// Convert streaming event to ResponseAPIResponse for processing
			responseAPIChunk = ConvertStreamEventToResponse(streamEvent)
		} else {
			// Skip this chunk if we can't parse it
			continue
		}

		if newCalls := countNewWebSearchSearchActions(responseAPIChunk.Output, webSearchSeen); newCalls > 0 {
			webSearchCount += newCalls
		}

		eventType := responseStreamEventType(fullResponse, streamEvent)
		snapshot := fullResponse != nil || streamEvent.Response != nil
		// A terminal event repeats the whole answer and ends the Chat stream.
		terminal := eventType == "response.completed" || eventType == "response.incomplete"
		terminalCompleted = terminalCompleted || terminal
		if responseAPIChunk.Error != nil {
			failure = responseAPIChunk.Error
		} else if eventType == "error" {
			failure = &model.Error{}
			if err := json.Unmarshal([]byte(data), failure); err != nil {
				failure = nil // the stream still ends without an answer
			}
		}

		// Convert Response API chunk to ChatCompletion streaming format. Its tool
		// calls come from the tracker, which knows what the client already has.
		chatCompletionChunk := ConvertResponseAPIStreamToChatCompletion(&responseAPIChunk)
		identity.observe(&responseAPIChunk)
		identity.stamp(chatCompletionChunk)
		choice := &chatCompletionChunk.Choices[0]
		if terminal || snapshot {
			choice.Delta.ToolCalls = toolCalls.observeResponse(&responseAPIChunk, terminal)
		} else {
			choice.Delta.ToolCalls = toolCalls.observe(streamEvent)
		}

		var text responseAnswerText
		if terminal || snapshot {
			names := make([]string, len(responseAPIChunk.Output))
			for position := range names {
				names[position] = items.name(responseAPIChunk.Output[position].Id, &position)
			}
			text = forwarded.answer(names, responseAPIChunk.Output)
			generated.answer(responseAPIChunk.Output)
		} else {
			name := items.ofEvent(streamEvent)
			text = forwarded.event(name, eventType, responseAPIChunk.Output)
			generated.event(name, streamEvent, responseAPIChunk.Output)
			if eventType == rawReasoningDeltaEvent {
				c.Set(streamReasoningSeenKey, true)
			}
		}
		text.fill(&choice.Delta)
		if sources.observe(eventType, responseAPIChunk.Output); terminal {
			choice.Delta.Annotations = sources.final(responseAPIChunk.Output)
		}

		// Accumulate usage information
		if responseAPIChunk.Usage != nil {
			lastUsage = responseAPIChunk.Usage
			if responseStreamHasTerminalUsage(fullResponse, streamEvent, &responseAPIChunk) {
				lifecycle.terminalReceipt = true
			}
		}
		if chatCompletionChunk.Usage != nil {
			usage = chatCompletionChunk.Usage
		}

		choice.FinishReason = nil
		if terminal {
			status := responseAPIChunk.Status
			if eventType == "response.incomplete" {
				status = "incomplete"
			}
			reason := chatFinishReason(status, responseAPIChunk.IncompleteDetails, toolCalls.emitted > 0, toolCalls.cutOff())
			choice.FinishReason = &reason
		} else if text.empty() && len(choice.Delta.ToolCalls) == 0 {
			continue // the event has nothing for a Chat client
		}
		if forwardedChunks > 0 {
			// Clients concatenate the fields of all deltas, so the role is sent once.
			choice.Delta.Role = ""
			if text.content == "" {
				choice.Delta.Content = nil
			}
		}

		if bridge != nil {
			if err := openai_compatible.RenderStreamChunkWithBridge(c, chatCompletionChunk); err != nil {
				streamErr = err
				break
			}
			forwardedChunks++
			continue
		}
		jsonStr, err := json.Marshal(chatCompletionChunk)
		if err != nil {
			lg.Error("error marshalling stream chunk", zap.Error(err))
			continue
		}
		render.StringData(c, string(jsonStr))
		forwardedChunks++
		if forwardedChunks == 1 {
			lg.Debug("first response api converted stream chunk flushed to client")
		}
	}

	if heartbeatErr := hbr.HeartbeatWriteErr(); hbr.HeartbeatsSent() > 0 || heartbeatErr != nil {
		fields := []zap.Field{zap.Int("heartbeats_sent", hbr.HeartbeatsSent()), zap.Bool("heartbeat_write_failed", heartbeatErr != nil)}
		returnedHeartbeat := errors.Is(heartbeatErr, lifecycle.writer.err) && (streamErr == nil || errors.Is(streamErr, lifecycle.writer.err))
		if heartbeatErr != nil && !returnedHeartbeat {
			fields = append(fields, zap.NamedError("heartbeat_write_err", heartbeatErr))
		}
		lg.Debug("heartbeat diagnostics", fields...)
	}

	if streamErr != nil {
		lg.Debug("stream forwarding interrupted",
			zap.Int("forwarded_chunks", forwardedChunks),
		)
		if errors.Is(streamErr, streaming.ErrQuotaExceeded) {
			return ErrorWrapper(streamErr, "insufficient_user_quota", http.StatusForbidden), responseText, usage
		}
		return ErrorWrapper(streamErr, lifecycle.failureCode(streamErr), http.StatusInternalServerError), responseText, usage
	}
	if !terminalCompleted && !doneRendered {
		if lifecycle.writer.err != nil {
			return nil, responseText, usage // the deferred cleanup reports the failed write
		}
		return unfinishedResponse(failure), responseText, usage
	}
	if bridge != nil {
		apiErr = finishBridgedStream(c, &usage, answered)
		return apiErr, responseText, usage
	}

	// The client speaks Chat Completions, whose streams always end with
	// [DONE], while a Responses upstream never sends one: its terminal
	// response.completed/response.incomplete event is the completion signal.
	// Render the Chat terminator only after that signal, so an interrupted or
	// failed upstream is never disguised as a complete stream.
	if !doneRendered {
		render.Done(c)
		doneRendered = true
	}

	// Record when upstream streaming is completed
	lg.Debug("completed response api converted stream forwarding",
		zap.Int("forwarded_chunks", forwardedChunks),
		zap.Bool("done_rendered", doneRendered),
		zap.Int("heartbeats_sent", hbr.HeartbeatsSent()),
	)

	return nil, responseText, usage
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
