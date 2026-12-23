package openai_compatible

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/render"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/streaming"
)

// unifiedStream relays one Chat stream.
type unifiedStream struct {
	*StreamingContext
	c        *gin.Context
	tracker  *streaming.QuotaTracker
	rewriter StreamRewriteHandler
	// id replaces the provider's chunk ids.
	id string
	// reasoningFormat is the field for extracted reasoning, empty when thinking is disabled.
	reasoningFormat string
	// receiptComplete states whether the last receipt covers all output, upstreamDone whether
	// [DONE] arrived, and finished whether the provider's answer ended.
	receiptComplete, upstreamDone, finished bool
	// reported is the provider's error event.
	reported *model.ErrorWithStatusCode
}

// UnifiedStreamProcessing relays a Chat stream of an OpenAI-compatible provider. Parameters:
// c is the request context, resp the provider's answer, promptTokens the admitted prompt,
// modelName selects the tokenizer, and enableThinking extracts <think> blocks. Returns: the
// failure or nil, and the usage of everything that was received, nil when nothing was.
func UnifiedStreamProcessing(c *gin.Context, resp *http.Response, promptTokens int, modelName string, enableThinking bool) (*model.ErrorWithStatusCode, *model.Usage) {
	logger := gmw.GetLogger(c).With(zap.String("model", modelName))
	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "application/json") && !strings.Contains(contentType, "text/event-stream") {
		return bufferedStreamAnswer(c, resp, logger), nil
	}

	s := &unifiedStream{StreamingContext: NewStreamingContext(logger, enableThinking), c: c,
		tracker: streaming.FromContext(c), rewriter: StreamRewriterFromContext(c), id: tracing.GenerateChatCompletionID(c)}
	if s.tracker != nil {
		streaming.ClaimProtocolObservation(c)
	}
	if enableThinking {
		// Providers without the query parameter use reasoning_content.
		if s.reasoningFormat = c.Query("reasoning_format"); s.reasoningFormat == "" {
			s.reasoningFormat = string(model.ReasoningFormatReasoningContent)
		}
	}
	cleanup, nativeTransportOwnsCancel := watchStreamBody(c, resp)
	defer cleanup()
	lineReader := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)
	common.SetEventStreamHeaders(c)

	for {
		line, err := lineReader.Next()
		if err != nil {
			if err = s.readFailure(err, nativeTransportOwnsCancel); err == nil {
				break
			}
			if errkind.HasOnlyCause(err, io.EOF) {
				if gmw.Ctx(c).Err() == nil {
					adaptor.RecordUpstreamResponseCompleted(c, resp)
				}
				break
			}
			failure := ErrorWrapper(err, "read_stream_failed", http.StatusInternalServerError)
			if s.tracker != nil {
				return failure, s.tracker.UsageSnapshot()
			}
			return failure, s.interruptedUsage(s.receiptComplete, promptTokens, modelName)
		}
		if line.Kind != commonsse.LineKindData {
			continue
		}
		payload := bytes.TrimLeft(line.Small[min(len("data:"), len(line.Small)):], " ")
		if line.Oversized {
			// The next call of the reader reports a transport error of this one.
			if payload, err = io.ReadAll(line.Large); err != nil {
				logger.Warn("failed to read oversized streaming chunk, skipping", zap.Error(err))
				continue
			}
		}
		if string(bytes.TrimSpace(payload)) == Done {
			if s.reported != nil {
				break // the provider ended its error report, not an answer
			}
			s.done(payload)
			continue
		}
		if failure := s.chunk(payload); failure != nil {
			usage := s.tracker.UsageSnapshot()
			FailStreamWithBridge(c, failure, usage)
			streaming.StopUpstream(c)
			return failure, usage
		}
	}

	if failure, ok := s.ValidateStreamCompletion(modelName, contentType); !ok {
		if s.tracker != nil {
			return failure, s.tracker.UsageSnapshot()
		}
		return failure, s.usage
	}
	usage := s.finalUsage(promptTokens, modelName)
	if s.reported != nil || !s.finished {
		return UnfinishedAnswer(s.reported), usage
	}
	handled := false
	if s.rewriter != nil {
		s.rewriter.FinalizeUsage(usage)
		handled, _ = s.rewriter.HandleDone(c)
	}
	if !handled && !s.doneRendered {
		render.Done(c)
	}
	if err := resp.Body.Close(); err != nil {
		return ErrorWrapper(err, "close_response_body_failed", http.StatusInternalServerError), usage
	}
	return nil, usage
}

// bufferedStreamAnswer returns the failure of a stream request that the provider answered
// with a JSON document. Parameters: c is the request context, resp the answer and
// logger the request's logger. Returns:
// the provider's own error when the document states one; both forms keep the provider's
// status and are marked as its failure for channel attribution.
func bufferedStreamAnswer(c *gin.Context, resp *http.Response, logger glog.Logger) *model.ErrorWithStatusCode {
	body, err, closeErr := readAndCloseResponseBody(c, resp)
	if err != nil {
		return ErrorWrapper(err, "read_error_response_failed", http.StatusInternalServerError)
	}
	if closeErr != nil {
		logger.Debug("failed to close upstream non-streaming error response body", zap.Error(closeErr))
	}
	logger.Error("provider answered a streaming request with a JSON document",
		zap.String("content_type", resp.Header.Get("Content-Type")), zap.Int("status_code", resp.StatusCode),
		zap.Int("body_bytes", len(body)), zap.Bool("body_logging_suppressed", true))
	var answer SlimTextResponse
	if err := json.Unmarshal(body, &answer); err == nil && answer.Error != nil && answer.Error.Type != "" {
		failure := &model.ErrorWithStatusCode{Error: *answer.Error, StatusCode: resp.StatusCode}
		failure.FromUpstream = true
		return failure
	}
	return UpstreamErrorWrapper(errors.Errorf("unexpected non-streaming response with %d bytes", len(body)),
		"unexpected_response_format", resp.StatusCode)
}

// readFailure interprets a read error of the provider's stream when the client has cancelled
// the request; other errors are returned unchanged. Parameters: err is the error and
// nativeTransport states whether the HTTP transport itself ended the read on cancellation.
// Returns: nil when the cancellation came after the complete answer, else the error to report.
func (s *unifiedStream) readFailure(err error, nativeTransport bool) error {
	canceled := gmw.Ctx(s.c).Err()
	switch {
	case canceled == nil:
		return err
	case nativeTransport && s.upstreamDone && s.receiptComplete && errkind.HasOnlyCause(err, canceled):
		// [DONE] alone is no proof: later output or a missing receipt is still a failure, and
		// so is any cause besides the cancellation.
		return nil
	case s.upstreamDone:
		return err
	case errkind.HasOnlyCause(err, io.EOF):
		return canceled // the end of a canceled body is no success
	case errors.Is(err, net.ErrClosed) && !errors.Is(err, canceled):
		// Keep both facts: the close can hide a genuine transport failure.
		return errors.Join(canceled, err)
	}
	return err
}

// done handles the provider's [DONE]. Parameters: payload is the marker as received.
func (s *unifiedStream) done(payload []byte) {
	s.upstreamDone, s.finished = true, true
	if s.rewriter != nil {
		handled, rendered := s.rewriter.HandleUpstreamDone(s.c)
		s.doneRendered = s.doneRendered || (handled && rendered)
		if handled {
			return
		}
	}
	render.StringData(s.c, string(payload))
	s.doneRendered = true
}

// chunk accounts for one chunk and forwards it. A malformed one is skipped. Parameters:
// payload is the data of the event. Returns: the failure when the user cannot pay for the
// chunk, which is then not delivered.
func (s *unifiedStream) chunk(payload []byte) *model.ErrorWithStatusCode {
	var chunk ChatCompletionsStreamResponse
	complete, err := decodeStreamReceipt(payload, &chunk)
	if err != nil {
		s.logger.Warn("failed to parse streaming chunk, skipping", zap.ByteString("chunk_data", payload[:min(len(payload), maxLoggedChunk)]), zap.Error(err))
		return nil
	}
	if len(chunk.Choices) == 0 && chunk.Usage == nil {
		if failure := ReportedFailure(payload); failure != nil {
			s.reported = failure
			return nil
		}
	}
	s.finished = s.finished || chunk.EndsAnswer()
	s.receiptComplete = NextStreamReceiptCompleteness(s.receiptComplete, complete, &chunk)
	chunk.Id = s.id
	if err := ObserveStreamChunk(s.c, &chunk); err != nil {
		return ErrorWrapper(err, "streaming_billing_failed", http.StatusForbidden)
	}

	s.ProcessStreamChunk(&chunk)
	for i := range chunk.Choices {
		toolnamesafe.RestoreToolCallNames(s.c, chunk.Choices[i].Delta.ToolCalls)
	}
	if s.rewriter != nil {
		handled, rendered := s.rewriter.HandleChunk(s.c, &chunk)
		s.doneRendered = s.doneRendered || (handled && rendered)
		if handled {
			return nil
		}
	}
	if s.reasoningFormat != "" {
		for i := range chunk.Choices {
			delta := &chunk.Choices[i].Delta
			if delta.ReasoningContent == nil {
				continue
			}
			delta.SetReasoningContent(s.reasoningFormat, *delta.ReasoningContent)
			// Another field than reasoning_content must not repeat it.
			if strings.ToLower(strings.TrimSpace(s.reasoningFormat)) != string(model.ReasoningFormatReasoningContent) {
				delta.ReasoningContent = nil
			}
		}
	}
	if HidesUsageChunk(s.c, len(chunk.Choices), chunk.Usage) {
		return nil
	}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		s.logger.Warn("failed to encode streaming chunk, skipping", zap.Error(err))
		return nil
	}
	render.StringData(s.c, string(encoded))
	return nil
}

// maxLoggedChunk bounds the part of a malformed chunk in the log.
const maxLoggedChunk = 4 << 10

// finalUsage returns the usage that settles the finished stream and that its last events
// show. Parameters: promptTokens is the admitted prompt and modelName selects the tokenizer.
func (s *unifiedStream) finalUsage(promptTokens int, modelName string) *model.Usage {
	usage := s.usage
	silent := usage != nil && usage.CompletionTokens == 0 && (s.responseTextBuilder.Len() > 0 || s.toolArgsTextBuilder.Len() > 0)
	if !s.receiptComplete || usage == nil || silent {
		usage = s.interruptedUsage(false, promptTokens, modelName)
	}
	// A complete receipt may predate later output, which the tracker knows.
	if s.tracker != nil && s.usage != nil {
		usage = s.tracker.UsageSnapshot()
	}
	if usage != nil {
		if usage.TotalTokens == 0 {
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
		usage.NormalizeCachedTokens()
		usage.NormalizeCacheWriteTokens()
	}
	return usage
}
