package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/render"
	commonsse "github.com/Laisky/one-api/common/sse"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// responseEventStream reads the events of a provider's Responses stream and keeps what both
// of its handlers need to know about them. Call next until it returns false, and finish at
// the end in any case.
type responseEventStream struct {
	*responseStreamLifecycle
	c     *gin.Context
	lg    glog.Logger
	lines *render.HeartbeatLineReader
	// event is the SSE event type of data, empty when the provider sent none, and data the
	// payload. next replaces both.
	event, data string
	// err interrupted the stream; it is nil at its end.
	err error
	// usage is the last receipt, searches the web searches of the answer and generated its
	// text, which prices an answer without a receipt.
	usage     *ResponseAPIUsage
	searches  map[string]struct{}
	generated responseGeneratedText
	items     responseStreamItems
	// delivered counts the events that the client got.
	delivered int
}

// responseEvent is one parsed event.
type responseEvent struct {
	// kind is the type of the event; a bare response object gets the type of its status.
	kind string
	// typed is nil for a bare response object.
	typed *ResponseAPIStreamEvent
	// content holds what the event carries. For a snapshot it is the whole response so far,
	// otherwise a part of the output item that item names, which is empty when the event
	// does not say.
	content  *ResponseAPIResponse
	snapshot bool
	item     string
}

// openResponseEvents prepares the client's event stream and the reader of the provider's.
// Parameters: c is the request context and resp the answer. Returns: the reader.
func openResponseEvents(c *gin.Context, resp *http.Response) *responseEventStream {
	lifecycle := beginResponseStream(c, resp)
	common.SetEventStreamHeaders(c)
	// Heartbeats prevent timeouts of reverse proxies (e.g. Cloudflare 524).
	lines := render.NewHeartbeatLineReader(c, commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize), render.DefaultHeartbeatInterval)
	return &responseEventStream{responseStreamLifecycle: lifecycle, c: c, lg: gmw.GetLogger(c), lines: lines, searches: map[string]struct{}{}}
}

// next reads the next payload into data, which can be the [DONE] sentinel. It takes no
// parameters. Returns: false when the stream ended or err interrupted it; a failed write to
// the client does the latter.
func (s *responseEventStream) next() bool {
	s.event = ""
	for s.err = s.writer.err; s.err == nil; s.err = s.writer.err {
		line, err := s.lines.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				s.err = err
			}
			return false
		}
		if line, s.err = boundedResponseStreamLine(line); s.err != nil {
			s.gap = true
			return false
		}
		text := line.Text()
		if event, found := strings.CutPrefix(text, "event:"); found {
			s.event = strings.TrimSpace(event)
			continue
		}
		payload, found := strings.CutPrefix(openai_compatible.NormalizeDataLine(text), dataPrefix)
		if found {
			s.data = payload
			s.lg.Debug("receive stream event", zap.String("event", payload))
			return true
		}
	}
	return false
}

// parse decodes data and records its paid parts: the receipt, the web searches and the
// generated text. It takes no parameters. Returns: the event, nil when data is unreadable.
func (s *responseEventStream) parse() *responseEvent {
	full, typed, err := ParseResponseAPIStreamEvent([]byte(s.data))
	if err != nil {
		s.lg.Debug("unparseable stream event", zap.String("chunk", s.data), zap.Error(err))
		return nil
	}
	event := &responseEvent{kind: responseStreamEventType(full, typed), typed: typed, content: full, snapshot: true}
	if typed != nil {
		content := ConvertStreamEventToResponse(typed)
		event.content, event.snapshot = &content, typed.Response != nil
	}
	countNewWebSearchSearchActions(event.content.Output, s.searches)
	if event.content.Usage != nil {
		s.usage = event.content.Usage
		s.terminalReceipt = s.terminalReceipt || responseStreamHasTerminalUsage(full, typed, event.content)
	}
	if event.snapshot {
		s.generated.answer(event.content.Output)
		return event
	}
	event.item = s.items.ofEvent(typed)
	s.generated.event(event.item, typed, event.content.Output)
	if event.kind == rawReasoningDeltaEvent {
		s.c.Set(streamReasoningSeenKey, true)
	}
	return event
}

// itemNames returns the names of the output items of a whole answer. Parameter output holds
// the items.
func (s *responseEventStream) itemNames(output []OutputItem) []string {
	names := make([]string, len(output))
	for position := range names {
		names[position] = s.items.name(output[position].Id, &position)
	}
	return names
}

// sent counts an event that was written to the client. It takes no parameters and returns
// nothing.
func (s *responseEventStream) sent() {
	if s.delivered++; s.delivered == 1 {
		s.lg.Debug("first response stream event flushed to client")
	}
}

// interruption returns the error of a stream that err interrupted. It takes no parameters.
func (s *responseEventStream) interruption() *model.ErrorWithStatusCode {
	s.lg.Debug("stream forwarding interrupted", zap.Int("forwarded_chunks", s.delivered))
	return ErrorWrapper(s.err, s.failureCode(s.err), http.StatusInternalServerError)
}

// finish ends the stream: it publishes the number of web searches and the uncertainty of the
// receipt, and closes the transport. Parameter apiErr is the handler's result, which a failed
// cleanup replaces when it is nil. Returns: nothing.
func (s *responseEventStream) finish(apiErr **model.ErrorWithStatusCode) {
	s.lines.Close()
	// The heartbeats explain timeouts of reverse proxies. Their error is logged only when no
	// caller reports it.
	if failure := s.lines.HeartbeatWriteErr(); s.lines.HeartbeatsSent() > 0 || failure != nil {
		fields := []zap.Field{zap.Int("heartbeats_sent", s.lines.HeartbeatsSent()), zap.Bool("heartbeat_write_failed", failure != nil)}
		if failure != nil && (!errors.Is(failure, s.writer.err) || (s.err != nil && !errors.Is(s.err, s.writer.err))) {
			fields = append(fields, zap.NamedError("heartbeat_write_err", failure))
		}
		s.lg.Debug("heartbeat diagnostics", fields...)
	}
	recordWebSearchInvocationCount(s.c, deriveWebSearchInvocationCount(len(s.searches), s.usage))
	s.responseStreamLifecycle.finish(s.c, apiErr)
	if s.gap || !s.terminalReceipt {
		s.c.Set(responseStreamEstimateKey, "response_stream_incomplete_or_missing_receipt")
	}
}

// renderError ends a native Responses stream with the protocol's error event. Parameters:
// failure is the error to tell the client and sequence the number of the event. It returns
// nothing; the writer keeps a failed write.
func (s *responseEventStream) renderError(failure *model.ErrorWithStatusCode, sequence int) {
	payload, err := json.Marshal(struct {
		Type           string `json:"type"`
		SequenceNumber int    `json:"sequence_number"`
		Code           any    `json:"code"`
		Message        string `json:"message"`
		Param          any    `json:"param"`
	}{"error", sequence, failure.Code, failure.Message, nil})
	if err != nil {
		s.lg.Error("encode the error event of a Responses stream", zap.Error(err))
		return
	}
	render.SSEEvent(s.c, "error", string(payload))
}
