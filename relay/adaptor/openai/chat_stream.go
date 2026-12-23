package openai

import (
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/conv"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/common/render"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/streaming"
)

const nativeChatReceiptCompleteKey = "one_api.native_chat_receipt_complete"

// chatStream is the state of one streamed Chat Completions or legacy completions answer.
type chatStream struct {
	c        *gin.Context
	lg       glog.Logger
	meta     *metalib.Meta
	tracker  *streaming.QuotaTracker
	rewriter openai_compatible.StreamRewriteHandler

	// text and reasoning are what the answer showed so far.
	text, reasoning strings.Builder
	usage           *model.Usage
	// receiptComplete reports that usage is a native receipt that states every counter.
	receiptComplete bool
	// finished records the end of the provider's answer and reported its error event.
	finished bool
	reported *model.ErrorWithStatusCode
	// doneRendered reports that the client has its terminal event.
	doneRendered bool
	// trackerErr ended the stream because its usage could not be funded.
	trackerErr error
}

// StreamHandler relays a streamed answer of OpenAI's Chat Completions or legacy
// completions API. Parameters: c is the client request, resp the provider's stream and
// relayMode the endpoint. Returns: the failure that ended the stream, the text it showed,
// reasoning first, and its usage, nil when the provider reported none.
func StreamHandler(c *gin.Context, resp *http.Response, relayMode int) (*model.ErrorWithStatusCode, string, *model.Usage) {
	c.Set(nativeChatReceiptCompleteKey, false)
	s := &chatStream{c: c, lg: gmw.GetLogger(c), meta: metalib.GetByContext(c), tracker: streaming.FromContext(c)}
	if s.tracker != nil {
		streaming.ClaimProtocolObservation(c)
	}
	s.rewriter, _ = c.Value(ctxkey.ResponseStreamRewriteHandler).(openai_compatible.StreamRewriteHandler)

	lineReader := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)
	common.SetEventStreamHeaders(c)
	// Heartbeats prevent reverse-proxy timeouts, such as Cloudflare's 524.
	hbr := render.NewHeartbeatLineReader(c, lineReader, render.DefaultHeartbeatInterval)
	defer hbr.Close()

	streamErr := s.read(hbr, relayMode)
	if hbr.HeartbeatsSent() > 0 || hbr.HeartbeatWriteErr() != nil {
		s.lg.Debug("heartbeat diagnostics",
			zap.Int("heartbeats_sent", hbr.HeartbeatsSent()),
			zap.NamedError("heartbeat_write_err", hbr.HeartbeatWriteErr()),
		)
	}

	// The tracker's receipt includes the output that followed the provider's. Without any
	// receipt the adaptor estimates the usage.
	if s.tracker != nil && s.usage != nil {
		s.usage = s.tracker.UsageSnapshot()
	}
	completeNativeReceipt := relayMode == relaymode.ChatCompletions && s.receiptComplete && s.usage != nil && s.usage.BillingEstimateReason == ""
	c.Set(nativeChatReceiptCompleteKey, completeNativeReceipt)
	if completeNativeReceipt && s.usage.TotalTokens == 0 {
		s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
	}
	s.usage.NormalizeCachedTokens()
	s.usage.NormalizeCacheWriteTokens()

	readFailure := s.end(streamErr)
	combined := s.reasoning.String() + s.text.String()
	c.Set(streamReasoningSeenKey, s.reasoning.Len() > 0)
	if err := resp.Body.Close(); err != nil {
		return ErrorWrapper(err, "close_response_body_failed", http.StatusInternalServerError), combined, s.usage
	}
	switch {
	case errors.Is(s.trackerErr, streaming.ErrQuotaExceeded):
		return ErrorWrapper(s.trackerErr, "insufficient_user_quota", http.StatusForbidden), combined, s.usage
	case s.trackerErr != nil:
		return ErrorWrapper(s.trackerErr, "streaming_billing_failed", http.StatusInternalServerError), combined, s.usage
	case readFailure != nil:
		return readFailure, combined, s.usage
	}

	recordUpstreamCompleted(c)
	if combined != "" || s.usage != nil {
		c.Set(ctxkey.ConvertedResponse, map[string]any{
			"stream":    true,
			"reasoning": s.reasoning.String(),
			"content":   combined,
			"usage":     s.usage,
		})
	}
	return nil, combined, s.usage
}

// read relays the provider's lines until the stream ends or cannot be funded. Parameters:
// lines are the provider's and relayMode is the endpoint. Returns: the read error that
// ended the stream, nil for its regular end.
func (s *chatStream) read(lines *render.HeartbeatLineReader, relayMode int) error {
	// OpenRouter usage chunks carry the operator's provider cost; settlement reads it from
	// the raw body, the client must not see it.
	scrubReportedCost := s.meta != nil && s.meta.ChannelType == channeltype.OpenRouter
	for s.trackerErr == nil {
		line, err := lines.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errors.WithStack(err)
		}
		if line.Oversized {
			s.frame(relayMode, line.Large, "")
			continue
		}

		data := openai_compatible.NormalizeDataLine(line.Text())
		if scrubReportedCost {
			data = openrouter.ScrubReportedCostLine(data)
		}
		s.lg.Debug("stream response", zap.String("event", data))
		if len(data) < dataPrefixLength || (data[:dataPrefixLength] != dataPrefix && data[:dataPrefixLength] != done) {
			continue // a blank line or another SSE field
		}
		if !strings.HasPrefix(data[dataPrefixLength:], done) {
			s.frame(relayMode, nil, data)
			continue
		}
		if s.reported != nil {
			return nil // the provider ended its error report, not an answer
		}
		s.finished = true
		if s.rewriter == nil || !s.rewrote(s.rewriter.HandleUpstreamDone(s.c)) {
			render.StringData(s.c, data)
			s.doneRendered = true
		}
	}
	return nil
}

// frame relays one data frame. Parameters: relayMode is the endpoint, large the payload of
// a frame that is too large for memory, nil otherwise, and data the whole line of every
// other frame.
func (s *chatStream) frame(relayMode int, large io.Reader, data string) {
	switch relayMode {
	case relaymode.ChatCompletions:
		s.chatFrame(large, data)
	case relaymode.Completions:
		s.completionsFrame(large, data)
	}
}

// chatFrame meters and forwards one Chat Completions chunk. Parameters are those of frame.
func (s *chatStream) chatFrame(large io.Reader, data string) {
	var (
		payload  []byte
		chunk    openai_compatible.ChatCompletionsStreamResponse
		complete bool
		err      error
	)
	if large == nil {
		payload = []byte(data[dataPrefixLength:])
	} else if payload, err = io.ReadAll(large); err != nil {
		err = errors.Wrap(err, "read stream chunk")
	}
	if err == nil {
		complete, err = openai_compatible.DecodeStreamReceipt(payload, &chunk)
	}
	if err != nil && large != nil {
		s.lg.Error("unmarshalling oversized stream data", zap.Error(logger.RedactJSONErrorValue(err)))
		return
	}
	if err != nil {
		s.lg.Error("unmarshalling stream data",
			// Provider chunks may contain private generated content.
			zap.String("data", logger.Redact(data)),
			zap.Int("data_bytes", len(data)),
			zap.Error(logger.RedactJSONErrorValue(err)))
		render.StringData(s.c, data) // the client may be able to read it
		return
	}
	if len(chunk.Choices) == 0 && chunk.Usage == nil {
		// Azure sends such chunks, and a provider's error event looks like one.
		if large == nil {
			s.reported = cmp.Or(openai_compatible.ReportedFailure(payload), s.reported)
		}
		return
	}
	s.finished = s.finished || chunk.EndsAnswer()
	s.receiptComplete = openai_compatible.NextStreamReceiptCompleteness(s.receiptComplete, complete, &chunk)
	renamed := s.restoreToolNames(&chunk, large != nil)

	// A receipt is observed work even if funding stops the stream before this very frame
	// is forwarded.
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}
	if chunk.UsageRestated && large == nil {
		data = dataPrefix + string(model.RewriteUsageCounters(payload, s.usage))
	}
	if s.tracker != nil {
		if err := openai_compatible.ObserveStreamChunk(s.c, &chunk, CountTokenText); err != nil {
			s.fail(err, errors.Is(err, streaming.ErrQuotaExceeded))
			return
		}
	}
	for i := range chunk.Choices {
		delta := &chunk.Choices[i].Delta
		s.reasoning.WriteString(deltaReasoning(delta))
		s.text.WriteString(conv.AsString(delta.Content) + string(delta.Refusal))
		for j := range delta.ToolCalls {
			s.text.WriteString(delta.ToolCalls[j].CallText())
		}
	}

	rewritten := s.rewriter != nil && s.rewrote(s.rewriter.HandleChunk(s.c, &chunk))
	if !rewritten && !s.forwardChat(&chunk, data, large != nil, renamed) {
		return
	}
	if chunk.Usage == nil {
		return
	}
	s.usage = chunk.Usage
	if s.tracker != nil {
		s.tracker.UpdateFinalUsage(chunk.Usage)
		if err := s.tracker.CheckAffordability(); err != nil {
			s.fail(err, true)
		}
	}
}

// restoreToolNames gives sanitized tool names back their client-facing spelling.
// Parameters: chunk is changed in place and oversized names its kind in the log. Returns:
// whether a name changed, without which the provider's own JSON is forwarded.
func (s *chatStream) restoreToolNames(chunk *openai_compatible.ChatCompletionsStreamResponse, oversized bool) bool {
	renamed := false
	for i := range chunk.Choices {
		renamed = toolnamesafe.RestoreToolCallNames(s.c, chunk.Choices[i].Delta.ToolCalls) || renamed
	}
	switch {
	case renamed && oversized:
		s.lg.Debug("restored sanitized tool names in oversized stream chunk")
	case renamed:
		s.lg.Debug("restored sanitized tool names in stream chunk")
	}
	return renamed
}

// forwardChat sends one Chat chunk to the client. Parameters: chunk is the decoded chunk,
// data its line, which an oversized one does not have, and renamed whether chunk differs
// from it. Returns: false for an oversized chunk that cannot be encoded.
func (s *chatStream) forwardChat(chunk *openai_compatible.ChatCompletionsStreamResponse, data string, oversized, renamed bool) bool {
	if !oversized && openai_compatible.HidesUsageChunk(s.c, len(chunk.Choices), chunk.Usage) {
		return true
	}
	if oversized || renamed {
		payload, err := json.Marshal(*chunk)
		switch {
		case err == nil:
			data = "data: " + string(payload)
		case oversized:
			s.lg.Error("marshalling oversized stream response", zap.Error(err))
			return false
		default:
			s.lg.Error("marshalling stream response after tool name restore", zap.Error(err))
		}
	}
	render.StringData(s.c, data)
	return true
}

// completionsFrame forwards and meters one legacy completions chunk. Parameters are those
// of frame.
func (s *chatStream) completionsFrame(large io.Reader, data string) {
	var chunk CompletionsStreamResponse
	if large != nil {
		if err := json.NewDecoder(large).Decode(&chunk); err != nil {
			s.lg.Error("error unmarshalling oversized completion stream response", zap.Error(logger.RedactJSONErrorValue(err)))
			return
		}
		payload, err := json.Marshal(chunk)
		if err != nil {
			s.lg.Error("error marshalling oversized completion stream response", zap.Error(err))
			return
		}
		render.StringData(s.c, "data: "+string(payload))
	} else {
		err := json.Unmarshal([]byte(data[dataPrefixLength:]), &chunk)
		// The data is sent as it came, also when it cannot be read.
		if err != nil || !openai_compatible.HidesUsageChunk(s.c, len(chunk.Choices), chunk.Usage) {
			render.StringData(s.c, data)
		}
		if err != nil {
			s.lg.Error("error unmarshalling stream response", zap.Error(logger.RedactJSONErrorValue(err)))
			return
		}
	}

	for _, choice := range chunk.Choices {
		s.finished = s.finished || choice.FinishReason != ""
		s.text.WriteString(choice.Text)
		if s.tracker == nil || s.meta == nil {
			continue
		}
		if tokens := CountTokenText(choice.Text, s.meta.ActualModelName); tokens > 0 {
			if err := s.tracker.RecordCompletionTokens(tokens); err != nil {
				s.fail(err, errors.Is(err, streaming.ErrQuotaExceeded))
				return
			}
		}
	}
	s.usage = completionsStreamUsage(s.tracker, chunk.Usage, s.usage)
}

// rewrote records what the rewriter, which answers in another API format, did with an
// event. Parameters: handled reports that it took the event and done that the client then
// has its terminal event. Returns: handled.
func (s *chatStream) rewrote(handled, done bool) bool {
	s.doneRendered = s.doneRendered || (handled && done)
	return handled
}

// fail ends the stream because its usage could not be funded, and tells the client.
// Parameters: err is the tracker's error and exhausted reports that the client is told
// that its quota is used up.
func (s *chatStream) fail(err error, exhausted bool) {
	s.trackerErr = err
	code, message, status := "streaming_billing_failed", "failed to track streaming usage", http.StatusInternalServerError
	if exhausted {
		code, message, status = "insufficient_user_quota", "user quota exhausted during streaming", http.StatusForbidden
	}
	if s.usage != nil {
		s.usage = s.tracker.UsageSnapshot()
	}
	s.doneRendered = true
	if openai_compatible.FailStreamWithBridge(s.c, ErrorWrapper(errors.New(message), code, status), s.usage) {
		return
	}
	event := map[string]any{"error": map[string]any{"message": message, "type": code, "code": code}}
	if err := render.ObjectData(s.c, event); err != nil {
		s.lg.Warn("failed to render streaming error", zap.Error(err))
	}
	render.Done(s.c)
}

// end lets the rewriter finish the client's stream. A [DONE] that the provider did not send
// is never made up. Parameters: streamErr is the read error that ended the stream, if any.
// Returns: the failure of a stream that broke, reported an error or ended before its
// answer did, for which the rewriter does nothing.
func (s *chatStream) end(streamErr error) *model.ErrorWithStatusCode {
	if s.trackerErr == nil {
		if streamErr != nil {
			return ErrorWrapper(streamErr, "read_stream_failed", http.StatusInternalServerError)
		}
		if s.reported != nil || !s.finished {
			return openai_compatible.UnfinishedAnswer(s.reported)
		}
	}
	if s.rewriter != nil {
		s.rewriter.FinalizeUsage(s.usage)
		if s.rewrote(s.rewriter.HandleDone(s.c)) {
			return nil
		}
	}
	if !s.doneRendered {
		s.lg.Warn("upstream chat completion stream ended without sending [DONE]")
	}
	return nil
}

// completionsStreamUsage takes the usage of one legacy completions chunk, after the
// chunk's own text was counted, because the receipt covers that text.
// Parameters: tracker funds the stream (may be nil), reported is the chunk's usage
// (usually nil) and current the latest usage so far. Returns: the latest usage.
func completionsStreamUsage(tracker *streaming.QuotaTracker, reported, current *model.Usage) *model.Usage {
	if reported == nil || (reported.PromptTokens == 0 && reported.CompletionTokens == 0) {
		return current
	}
	reported.RestateFromTotal()
	if tracker != nil {
		tracker.UpdateFinalUsage(reported)
	}
	return reported
}

// deltaReasoning returns the reasoning text of a message delta, which providers send in
// either of two fields. Parameters: delta is the message.
func deltaReasoning(delta *model.Message) string {
	text := ""
	for _, part := range []*string{delta.Reasoning, delta.ReasoningContent} {
		if part != nil {
			text += *part
		}
	}
	return text
}
