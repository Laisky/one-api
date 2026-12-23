package anthropic

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/render"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/model"
)

// maxClaudeHTTPPayload bounds each decoded upstream JSON object, not the overall SSE stream.
const maxClaudeHTTPPayload = 32 << 20

// claudeHTTPError wraps protocol and delivery failures without logging payloads.
func claudeHTTPError(err error) *model.ErrorWithStatusCode {
	return &model.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: model.Error{
		Type: "upstream_error", Code: "claude_response_failed", Message: "Claude response failed", RawError: errors.Wrap(err, "Claude HTTP response"),
	}}
}

// retainedHTTPUsage preserves a verified receipt or labels an accepted response of unknown cost.
func retainedHTTPUsage(receipt *httpUsageReceipt) *model.Usage {
	usage := receipt.snapshot()
	if usage == nil {
		usage = &model.Usage{}
	}
	if !receipt.complete() {
		usage.BillingEstimateReason = "incomplete_usage_after_accepted_claude_http"
	}
	return usage
}

// ClaudeNativeStreamHandler preserves named native SSE and cumulative receipts through clean completion.
func ClaudeNativeStreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	return handleClaudeHTTPStream(c, resp, true)
}

// StreamHandler converts Claude SSE to Chat or Responses without inventing successful termination.
func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	return handleClaudeHTTPStream(c, resp, false)
}

// handleClaudeHTTPStream validates receipts and framing, retaining usage when reading or writing fails.
func handleClaudeHTTPStream(c *gin.Context, resp *http.Response, native bool) (result *model.ErrorWithStatusCode, usage *model.Usage) {
	stream := newStream(c, native)
	defer func() {
		if usage == nil {
			usage = retainedHTTPUsage(&stream.receipt)
		}
		if result != nil && !stream.finished {
			usage.BillingEstimateReason = "incomplete_stream_usage_after_accepted_claude_http"
		}
		// Server-tool work already performed upstream stays billable even when
		// the stream later fails; the tally never sums repeated receipts.
		RecordServerToolInvocations(c, stream.receipt.tools.counts())
	}()
	if resp == nil || resp.Body == nil {
		return claudeHTTPError(errors.New("missing Claude response body")), nil
	}
	defer WatchClient(c)()
	common.SetEventStreamHeaders(c)
	if native {
		CopyClaudeResponseHeaders(c.Writer.Header(), resp.Header)
	}
	err := consumeHTTPEvents(c, stream, resp.Body)
	if err == nil && !stream.Complete() {
		err = errors.Wrap(io.ErrUnexpectedEOF, "incomplete Claude stream")
	}
	if closeErr := resp.Body.Close(); err == nil {
		err = errors.Wrap(closeErr, "close Claude stream")
	}
	if err == nil && c.Request != nil {
		err = errors.WithStack(c.Request.Context().Err())
	}
	if err == nil {
		err = deliveryError(c)
	}
	if err != nil {
		return claudeHTTPError(err), nil
	}
	usage = stream.Usage()
	if err := stream.Finish(c, usage); err != nil {
		return claudeHTTPError(err), usage
	}
	return nil, usage
}

// consumeHTTPEvents feeds the SSE events of a response to stream. Parameters: c is the
// request context, stream the answer and body the response body. Returns: the first
// failure, nil at the end of the body.
func consumeHTTPEvents(c *gin.Context, stream *Stream, body io.Reader) error {
	reader := render.NewHeartbeatLineReader(c, commonsse.NewLineReader(body, commonsse.DefaultLineBufferSize), render.DefaultHeartbeatInterval)
	defer reader.Close()
	label := ""
	for {
		line, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := deliveryError(c); err != nil {
			return err // a heartbeat did not reach the client
		}
		switch line.Kind {
		case commonsse.LineKindEvent:
			label = strings.TrimSpace(strings.TrimPrefix(line.Text(), "event:"))
		case commonsse.LineKindData:
			raw, err := httpEventData(line)
			if err != nil {
				return err
			}
			if !bytes.Equal(raw, []byte("[DONE]")) {
				if err := checkEventLabel(label, raw); err != nil {
					return err
				}
				if err := stream.Consume(c, raw); err != nil {
					return err
				}
			}
			label = ""
		}
	}
}

// httpEventData returns the JSON of a data line. Parameters: line is the line. Returns: the
// bytes, or an error for a broken or excessive one.
func httpEventData(line commonsse.Line) ([]byte, error) {
	if !line.Oversized {
		return bytes.TrimSpace(bytes.TrimPrefix(line.Small, []byte("data:"))), nil
	}
	raw, err := io.ReadAll(io.LimitReader(line.Large, maxClaudeHTTPPayload+1))
	if err != nil {
		return nil, errors.Wrap(err, "read large Claude SSE object")
	}
	if len(raw) > maxClaudeHTTPPayload {
		return nil, errors.New("Claude SSE object exceeds gateway 32 MiB limit")
	}
	return raw, nil
}

// checkEventLabel compares the event line of an SSE event with its JSON. Parameters: label
// is the event name, "" without one, and raw the JSON. Returns: an error when they differ.
func checkEventLabel(label string, raw []byte) error {
	if label == "" {
		return nil
	}
	var event struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return errors.Wrap(err, "decode Claude SSE object")
	}
	if event.Type != label {
		return errors.New("Claude SSE event label contradicts its JSON type")
	}
	return nil
}

// ClaudeNativeHandler retains opaque native response fields while extracting a verified receipt.
func ClaudeNativeHandler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	return handleClaudeHTTPJSON(c, resp, modelName, true)
}

// Handler converts a non-streaming Claude response, returning usage even on failed delivery.
func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	return handleClaudeHTTPJSON(c, resp, modelName, false)
}

// handleClaudeHTTPJSON validates usage independently of content and checks the final downstream write.
func handleClaudeHTTPJSON(c *gin.Context, resp *http.Response, modelName string, native bool) (result *model.ErrorWithStatusCode, usage *model.Usage) {
	receipt := httpUsageReceipt{requested: loadRequestedInference(c)}
	admissionRejected := false
	defer func() {
		if admissionRejected {
			return
		}
		if usage == nil {
			usage = retainedHTTPUsage(&receipt)
		}
		RecordServerToolInvocations(c, receipt.tools.counts())
	}()
	if resp == nil || resp.Body == nil {
		return claudeHTTPError(errors.New("missing Claude response body")), nil
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxClaudeHTTPPayload+1))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return claudeHTTPError(errors.Wrap(readErr, "read Claude response")), nil
	}
	if len(raw) > maxClaudeHTTPPayload {
		return claudeHTTPError(errors.New("Claude response exceeds gateway 32 MiB limit")), nil
	}
	var envelope struct {
		Type    string          `json:"type"`
		Model   string          `json:"model"`
		Usage   json.RawMessage `json:"usage"`
		Content json.RawMessage `json:"content"`
		Error   Error           `json:"error"`
	}
	if err := decodeClaudeJSON(raw, &envelope); err != nil {
		return claudeHTTPError(err), nil
	}
	receipt.model = envelope.Model
	if err := receipt.apply(envelope.Usage); err != nil {
		return claudeHTTPError(err), nil
	}
	receipt.tools.observeContent(envelope.Content)
	if closeErr != nil {
		return claudeHTTPError(errors.Wrap(closeErr, "close Claude response")), nil
	}
	if envelope.Error.Type != "" {
		status, cause := resp.StatusCode, errors.New("Claude returned an error envelope")
		if status < http.StatusBadRequest {
			status = http.StatusBadGateway
		}
		if admission := claudeAdmissionStatus(resp.StatusCode, envelope.Type, envelope.Error.Type, envelope.Usage); admission != 0 {
			// Clean read, JSON decoding, receipt validation, and Close all succeeded.
			// Only this narrow proof can release a forwarded request's reservation.
			admissionRejected = true
			status, cause = admission, errors.WithStack(&admissionRejectionError{})
		}
		return &model.ErrorWithStatusCode{StatusCode: status, Error: model.Error{Type: model.ErrorType(envelope.Error.Type), Code: envelope.Error.Type,
			Message: envelope.Error.Message, FromUpstream: true, RawError: cause}}, nil
	}
	if envelope.Type != "message" || !receipt.complete() {
		return claudeHTTPError(errors.New("Claude response has no valid message and complete usage")), nil
	}
	usage = receipt.snapshot()
	body, err := raw, error(nil)
	if !native {
		body, err = ConvertAnswer(c, raw, modelName, usage)
	} else if modelName != "" && envelope.Model != modelName {
		body, err = renameModel(raw, modelName)
	}
	if err != nil {
		return claudeHTTPError(err), usage
	}
	c.Header("Content-Type", "application/json")
	CopyClaudeResponseHeaders(c.Writer.Header(), resp.Header)
	c.Status(resp.StatusCode)
	if err := WriteAnswer(c, body); err != nil {
		return claudeHTTPError(err), usage
	}
	return nil, usage
}

// renameModel replaces the model of a native answer and keeps every other field.
// Parameters: raw is the answer and name the model to show. Returns: the new JSON.
func renameModel(raw []byte, name string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errors.Wrap(err, "decode native Claude fields")
	}
	encodedName, err := json.Marshal(name)
	if err != nil {
		return nil, errors.Wrap(err, "encode response model")
	}
	fields["model"] = encodedName
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(fields); err != nil {
		return nil, errors.Wrap(err, "encode native Claude response")
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// ConvertAnswer converts a complete Claude message to a Chat answer. Parameters: c is the
// request context, raw the message, name the model to show and usage the billable usage.
// Returns: the JSON of the answer.
func ConvertAnswer(c *gin.Context, raw []byte, name string, usage *model.Usage) ([]byte, error) {
	var response Response
	if err := decodeClaudeJSON(raw, &response); err != nil {
		return nil, err
	}
	converted := ResponseClaude2OpenAI(c, &response)
	converted.Model, converted.Usage = name, *usage
	encoded, err := json.Marshal(converted)
	return encoded, errors.Wrap(err, "encode converted Claude response")
}

// WriteAnswer writes a buffered answer to the client. Parameters: c is the request context
// and body the answer. Returns: an error also for a short write.
func WriteAnswer(c *gin.Context, body []byte) error {
	n, err := c.Writer.Write(body)
	if err == nil && n != len(body) {
		err = io.ErrShortWrite
	}
	return errors.Wrap(err, "write Claude response")
}
