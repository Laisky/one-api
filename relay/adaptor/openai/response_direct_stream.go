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
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/render"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// ResponseAPIDirectStreamHandler processes streaming responses from Response API format and passes them through directly
// This function is used for direct Response API streaming requests that don't need conversion back to ChatCompletion format
// Returns error (if any), accumulated response text, and token usage information
func ResponseAPIDirectStreamHandler(c *gin.Context, resp *http.Response, relayMode int) (apiErr *model.ErrorWithStatusCode, responseText string, usage *model.Usage) {
	lg := gmw.GetLogger(c)
	// Initialize accumulators for the response
	var lastUsage *ResponseAPIUsage
	webSearchSeen := make(map[string]struct{})
	webSearchCount := 0
	lifecycle := beginResponseStream(c, resp)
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
	}()
	var lastFullResponse *ResponseAPIResponse
	var items responseStreamItems
	var generated responseGeneratedText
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

	lg.Debug("forwarding response api native stream to client",
		zap.Int("relay_mode", relayMode),
		zap.Bool("flush_supported", flushSupported),
	)

	doneRendered := false
	terminalEventSeen := false
	lastSequence := 0
	forwardedChunks := 0
	var streamErr error

	// pendingEventType tracks the SSE "event:" line that precedes each "data:" line.
	// The Responses API uses typed SSE events (e.g. "event: response.output_text.delta")
	// and we must forward them faithfully so the client sees the same wire format as the
	// upstream official API.
	pendingEventType := ""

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

		lineText := line.Text()

		// Capture SSE "event:" lines to forward alongside the subsequent "data:" line.
		if strings.HasPrefix(lineText, "event:") {
			pendingEventType = strings.TrimSpace(strings.TrimPrefix(lineText, "event:"))
			continue
		}

		data := openai_compatible.NormalizeDataLine(lineText)

		lg.Debug("receive stream event", zap.String("event", data))

		if !strings.HasPrefix(data, dataPrefix) {
			continue
		}
		data = data[dataPrefixLength:]

		if data == done {
			if !doneRendered {
				render.Done(c)
				doneRendered = true
			}
			break
		}

		// Parse the Response API streaming chunk
		fullResponse, streamEvent, err := ParseResponseAPIStreamEvent([]byte(data))
		if err != nil {
			// Log the error with more context but continue processing
			lg.Debug("skipping unparseable stream chunk", zap.String("chunk", data), zap.Error(err))
			// Still forward the raw event to the client even if we can't parse it
			// internally — be a faithful proxy.
			render.SSEEvent(c, pendingEventType, data)
			pendingEventType = ""
			forwardedChunks++
			continue
		}

		// Handle full response events (like response.completed)
		var responseAPIChunk ResponseAPIResponse
		if fullResponse != nil {
			responseAPIChunk = *fullResponse
			lastFullResponse = fullResponse
			terminalEventSeen = terminalEventSeen || (fullResponse.Status != "in_progress" && fullResponse.Status != "queued")
		} else if streamEvent != nil {
			// Convert streaming event to ResponseAPIResponse for processing
			responseAPIChunk = ConvertStreamEventToResponse(streamEvent)
			if streamEvent.Response != nil {
				lastFullResponse = streamEvent.Response
			}
			lastSequence = max(lastSequence, streamEvent.SequenceNumber)
			switch streamEvent.Type {
			case "response.completed", "response.failed", "response.incomplete", "error":
				terminalEventSeen = true
			}
		} else {
			// Still forward — don't silently drop events the client expects.
			render.SSEEvent(c, pendingEventType, data)
			pendingEventType = ""
			forwardedChunks++
			continue
		}

		if newCalls := countNewWebSearchSearchActions(responseAPIChunk.Output, webSearchSeen); newCalls > 0 {
			webSearchCount += newCalls
		}

		// Collect the generated text, which prices an answer without a receipt.
		// Response objects repeat the whole output, other events one item of it.
		if streamEvent == nil || streamEvent.Response != nil {
			generated.answer(responseAPIChunk.Output)
		} else {
			if streamEvent.Type == rawReasoningDeltaEvent {
				c.Set(streamReasoningSeenKey, true)
			}
			generated.event(items.ofEvent(streamEvent), streamEvent, responseAPIChunk.Output)
		}

		// Accumulate usage information
		if responseAPIChunk.Usage != nil {
			lastUsage = responseAPIChunk.Usage
			if responseStreamHasTerminalUsage(fullResponse, streamEvent, &responseAPIChunk) {
				lifecycle.terminalReceipt = true
			}
			if convertedUsage := responseAPIChunk.Usage.ToModelUsage(); convertedUsage != nil {
				usage = convertedUsage
			}
			data = string(responseAPIChunk.Usage.restatedBody([]byte(data)))
		}

		// Pass through the original Response API event directly to client,
		// including the SSE event type to match upstream wire format.
		render.SSEEvent(c, pendingEventType, data)
		pendingEventType = ""
		forwardedChunks++
		if forwardedChunks == 1 {
			lg.Debug("first response api native stream chunk flushed to client")
		}
	}

	responseText = generated.text("")

	// Log heartbeat diagnostics regardless of error state — critical for
	// debugging reverse-proxy timeout (524) issues.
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
		apiErr = ErrorWrapper(streamErr, lifecycle.failureCode(streamErr), http.StatusInternalServerError)
		if lifecycle.writer.err == nil && c.Request.Context().Err() == nil {
			renderResponseStreamError(c, apiErr, lastSequence+1)
		}
		return apiErr, responseText, usage
	}

	// Never fabricate the provider's own end of the stream. An answer that broke off ends
	// with the protocol's error event, so that the client does not take it for a whole one.
	if !doneRendered && !terminalEventSeen && lifecycle.writer.err == nil {
		lg.Warn("upstream stream ended before its terminal event",
			zap.Int("forwarded_chunks", forwardedChunks),
		)
		apiErr = openai_compatible.UnfinishedAnswer(nil)
		renderResponseStreamError(c, apiErr, lastSequence+1)
		return apiErr, responseText, usage
	}

	// Record when upstream streaming is completed
	lg.Debug("completed response api native stream forwarding",
		zap.Int("forwarded_chunks", forwardedChunks),
		zap.Bool("done_rendered", doneRendered),
		zap.Bool("terminal_event_seen", terminalEventSeen),
		zap.Int("heartbeats_sent", hbr.HeartbeatsSent()),
	)

	if lastFullResponse != nil {
		c.Set(ctxkey.ConvertedResponse, *lastFullResponse)
	} else if responseText != "" || usage != nil {
		c.Set(ctxkey.ConvertedResponse, map[string]any{
			"stream":  true,
			"content": responseText,
			"usage":   usage,
		})
	}

	return nil, responseText, usage
}

// renderResponseStreamError ends a native Responses stream with the protocol's error event.
// Parameters: c is the request context, failure the error to tell the client and sequence
// the number of the event. It returns nothing; the writer keeps a failed write.
func renderResponseStreamError(c *gin.Context, failure *model.ErrorWithStatusCode, sequence int) {
	payload, err := json.Marshal(struct {
		Type           string `json:"type"`
		SequenceNumber int    `json:"sequence_number"`
		Code           any    `json:"code"`
		Message        string `json:"message"`
		Param          any    `json:"param"`
	}{"error", sequence, failure.Code, failure.Message, nil})
	if err != nil {
		gmw.GetLogger(c).Error("encode the error event of a Responses stream", zap.Error(err))
		return
	}
	render.SSEEvent(c, "error", string(payload))
}
