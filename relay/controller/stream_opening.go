package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/render"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

const (
	// streamOpeningWait bounds how long the client waits for the headers of its stream.
	// After it the stream starts without an answer, so that proxies see keep-alives.
	streamOpeningWait = render.DefaultHeartbeatInterval
	// maxStreamOpening bounds the bytes that are held back before the first event.
	maxStreamOpening = 1 << 20
)

// errStreamWithoutAnswer says that a provider's stream ended before its first event.
var errStreamWithoutAnswer = errors.New("the provider's stream ended without an answer")

// streamOpening holds the start of a provider's event stream back until its first event.
// Nothing before that event is an answer: comments, a lone [DONE] or half an event.
type streamOpening struct {
	io.ReadCloser
	// known is closed when the first event or the end of the stream was read. The fields
	// below are written before that and belong to the reader afterwards.
	known    chan struct{}
	head     []byte
	err      error
	answered bool
	// reported is the provider's error in a stream that holds nothing else.
	reported *relaymodel.ErrorWithStatusCode
}

// awaitStreamOpening waits for the first event of a provider's stream before anything is
// sent to the client. Call it right before the adaptor reads the answer; the body stays
// complete. Parameters: c is the attempt's context, meta its request, resp the answer and
// receipt its usage observer. Returns: the failure of a stream that ended without an event,
// for which the client can still get an answer from another channel or an error status, and
// the usage to charge: what the answer states, or an empty one, which settles at the output
// that the provider may have generated (settleUnmeasuredOutput). The usage is nil when the
// provider reported an error or sent a document instead of a stream, which is often an
// error in its own format, and for the paid tools of DeepSeek; the retry policy then owns
// the reservation. It returns no failure for every other answer, for a cancelled request
// and for a stream that stays silent for streamOpeningWait; such a stream fails while the
// adaptor reads it.
func awaitStreamOpening(c *gin.Context, meta *metalib.Meta, resp *http.Response, receipt *answerReceipt) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	failure := unansweredStream(c, meta, resp)
	usage := receipt.recover(c, nil, failure)
	if failure == nil || usage != nil || failure.FromUpstream || !isEventStreamResponse(resp) || tooling.ConservativeDeepSeekToolQuota(c) > 0 {
		return usage, failure
	}
	allowRetryAfterSettlement(c)
	return &relaymodel.Usage{}, failure
}

// unansweredStream implements awaitStreamOpening without its usage. Parameters and the
// returned failure are the same.
func unansweredStream(c *gin.Context, meta *metalib.Meta, resp *http.Response) *relaymodel.ErrorWithStatusCode {
	if resp == nil || resp.Body == nil || resp.StatusCode/100 != 2 || !meta.IsStream || !answersInEvents(meta, resp) {
		return nil
	}
	opening := &streamOpening{ReadCloser: resp.Body, known: make(chan struct{})}
	resp.Body = opening
	go opening.scan()
	timer := time.NewTimer(streamOpeningWait)
	defer timer.Stop()
	select {
	case <-opening.known:
	case <-timer.C:
		return nil
	case <-c.Request.Context().Done():
		return nil
	}
	if opening.answered || c.Request.Context().Err() != nil {
		return nil
	}
	gmw.GetLogger(c).Warn("provider stream ended without an answer",
		zap.Int("received_bytes", len(opening.head)), zap.Bool("provider_reported_error", opening.reported != nil), zap.NamedError("read_error", opening.err))
	if err := opening.Close(); err != nil {
		gmw.GetLogger(c).Debug("close the provider stream without an answer", zap.Error(err))
	}
	if opening.reported == nil {
		// A document instead of a stream is often an error in the provider's own format.
		if stated := relayErrorFromUpstreamBody(resp, opening.head, nil); stated.Code != codeBadResponseStatus {
			stated.StatusCode, opening.reported = http.StatusBadGateway, stated
		}
	}
	if opening.reported != nil {
		return opening.reported
	}
	return openai_compatible.ErrorWrapper(errStreamWithoutAnswer, "unusable_upstream_response", http.StatusBadGateway)
}

// answersInEvents reports whether the adaptor reads resp as server-sent events and ignores
// everything else in it. Parameters: meta is the request and resp a success answer. It
// returns false for the media types of other stream formats, and for the providers whose
// adaptor turns a JSON answer into a stream.
func answersInEvents(meta *metalib.Meta, resp *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	switch mediaType {
	case "text/event-stream", "text/html":
		return true
	case "application/json":
		return meta.ChannelType != channeltype.Replicate && meta.ChannelType != channeltype.DeepL && meta.ChannelType != channeltype.PaLM
	}
	return false
}

// scan reads the stream up to its first event. It takes no parameters and returns nothing;
// known announces the result.
func (s *streamOpening) scan() {
	defer close(s.known)
	buffer := make([]byte, 4<<10)
	line, searched := 0, 0 // the start of the current line and the end of its searched part
	for {
		n, err := s.ReadCloser.Read(buffer)
		s.head = append(s.head, buffer[:n]...)
		for {
			end := bytes.IndexByte(s.head[searched:], '\n')
			if end < 0 {
				searched = len(s.head)
				break
			}
			end += searched
			if s.answered = s.isEvent(s.head[line:end]); s.answered {
				s.err = err
				return
			}
			line, searched = end+1, end+1
		}
		if err != nil {
			s.err, s.answered = err, s.isEvent(s.head[line:])
			return
		}
		if s.answered = len(s.head) > maxStreamOpening; s.answered {
			return
		}
	}
}

// isEvent reports whether a line carries an event of an answer. Parameters: line is one
// line, or the rest of the stream at its end. It returns false for a payload that is cut
// off and for a bare error object, which it keeps as the provider's report.
func (s *streamOpening) isEvent(line []byte) bool {
	payload, found := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	payload = bytes.TrimSpace(payload)
	if !found || len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return false
	}
	if payload[0] != '{' {
		return true // some providers stream plain text
	}
	var event struct {
		Type    string          `json:"type"`
		Choices json.RawMessage `json:"choices"`
	}
	if err := json.Unmarshal(payload, &event); err != nil {
		return json.Valid(payload) // valid, only with other field types
	}
	if event.Type == "" && event.Choices == nil {
		if reported := openai_compatible.ReportedFailure(payload); reported != nil {
			s.reported = reported
			return false
		}
	}
	return true
}

// Unwrap exposes the provider body, so that transport cancellation provenance sees through
// this reader. It takes no parameters and returns the wrapped body.
func (s *streamOpening) Unwrap() io.ReadCloser { return s.ReadCloser }

// Read returns the held start of the stream and then the rest. A stream without an event
// never looks finished: its end is an error, and its [DONE] is not shown. Parameters and
// returns follow io.Reader.
func (s *streamOpening) Read(p []byte) (int, error) {
	<-s.known
	switch {
	case !s.answered && (s.err == nil || errors.Is(s.err, io.EOF)):
		return 0, errStreamWithoutAnswer
	case !s.answered:
		return 0, s.err
	case len(s.head) > 0:
		n := copy(p, s.head)
		s.head = s.head[n:]
		return n, nil
	case s.err != nil:
		return 0, s.err
	}
	return s.ReadCloser.Read(p)
}
