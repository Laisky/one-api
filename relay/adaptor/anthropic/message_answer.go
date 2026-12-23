package anthropic

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// messageAnswer is one buffered answer of the Messages API, a message or an error envelope.
type messageAnswer struct {
	Type    string          `json:"type"`
	Model   string          `json:"model"`
	Usage   json.RawMessage `json:"usage"`
	Content json.RawMessage `json:"content"`
	Error   Error           `json:"error"`

	receipt httpUsageReceipt
}

// readMessageAnswer decodes an answer and its receipt independently of the content.
// Parameters: c is the request context whose dispatched body the answer belongs to and may
// be nil, and raw is the JSON. Returns: the answer, or an error for an excessive or
// malformed one and for negative or overflowing counters.
func readMessageAnswer(c *gin.Context, raw []byte) (*messageAnswer, error) {
	if len(raw) > maxClaudeHTTPPayload {
		return nil, errors.New("Claude response exceeds gateway 32 MiB limit")
	}
	answer := &messageAnswer{}
	if err := decodeClaudeJSON(raw, answer); err != nil {
		return nil, err
	}
	answer.receipt.model, answer.receipt.requested = answer.Model, loadRequestedInference(c)
	if err := answer.receipt.apply(answer.Usage); err != nil {
		return nil, err
	}
	answer.receipt.tools.observeContent(answer.Content)
	return answer, nil
}

// failure returns the error envelope of the answer. Parameters: status is the HTTP status
// for the client and cause describes the failure to the gateway. Returns: the error, marked
// as the provider's own.
func (m *messageAnswer) failure(status int, cause error) *model.ErrorWithStatusCode {
	return &model.ErrorWithStatusCode{StatusCode: status, Error: model.Error{Type: model.ErrorType(m.Error.Type), Code: m.Error.Type,
		Message: m.Error.Message, FromUpstream: true, RawError: cause}}
}

// admissionRejection returns the refusal of a request that Claude never worked on. Only
// this narrow proof can release a forwarded request's reservation, so the caller must have
// read and closed the response without an error. Parameters: httpStatus is the status of
// the response. Returns: the refusal with its private proof, or nil for any other answer.
func (m *messageAnswer) admissionRejection(httpStatus int) *model.ErrorWithStatusCode {
	status := claudeAdmissionStatus(httpStatus, m.Type, m.Error.Type, m.Usage)
	if status == 0 {
		return nil
	}
	return m.failure(status, errors.WithStack(&admissionRejectionError{}))
}

// ParseClaudeMessageAdmissionRejection reuses the native admission proof for an
// internal MCP round. Parameters: body is the complete bounded HTTP response,
// httpStatus is its actual status, and closeErr is the original body's Close
// result. The caller must first finish reading without error. Returns: a private
// proof only after clean close, JSON and receipt validation; otherwise nil.
func ParseClaudeMessageAdmissionRejection(body []byte, httpStatus int, closeErr error) *model.ErrorWithStatusCode {
	if closeErr != nil {
		return nil
	}
	answer, err := readMessageAnswer(nil, body)
	if err != nil {
		return nil // no proof; the caller reports the unreadable round
	}
	return answer.admissionRejection(httpStatus)
}

// ParseClaudeMessageUsage extracts bounded native message billing evidence.
// Parameters: c is the request context whose dispatched body the message answers
// and may be nil, and body is one upstream JSON message. Returns: the shared
// validated token receipt, with the existing estimate label for missing counters,
// or an error for malformed/negative/overflowing evidence. It does not record tools.
func ParseClaudeMessageUsage(c *gin.Context, body []byte) (*model.Usage, error) {
	answer, err := readMessageAnswer(c, body)
	if err != nil {
		return nil, errors.Wrap(err, "read Claude usage message")
	}
	if answer.Type != "message" || answer.Error.Type != "" {
		return nil, errors.New("Claude usage evidence is not a successful message")
	}
	return retainedHTTPUsage(&answer.receipt), nil
}

// MessageUsage reads the receipt of one complete message for a platform whose transport
// this package does not read. Parameters: c is the request context whose dispatched body the
// message answers, name the model that the provider names and raw the usage member. Returns:
// the usage, nil without any counter; whether it states both input and output; and an error
// for malformed, negative or overflowing counters.
func MessageUsage(c *gin.Context, name string, raw json.RawMessage) (*model.Usage, bool, error) {
	receipt := httpUsageReceipt{requested: loadRequestedInference(c), model: name}
	err := receipt.apply(raw)
	return receipt.snapshot(), receipt.complete(), err
}
