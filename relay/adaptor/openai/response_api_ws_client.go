package openai

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	rmodel "github.com/Laisky/one-api/relay/model"
)

// ResponseWSFirstEventTimeout is how long a caller that named no model in its
// handshake may take to send its first event. Nothing is reserved and no provider is
// connected while the gateway waits. Tests shorten it.
var ResponseWSFirstEventTimeout = 5 * time.Minute

const (
	// responseWSFirstEventLimitMB bounds the first event when the operator has removed
	// the limit of a request body.
	responseWSFirstEventLimitMB = 128
	// responseWSRefusalTimeout bounds the delivery of a refusal to a caller that does
	// not read.
	responseWSRefusalTimeout = 5 * time.Second
	// responseWSMissingModelCode is the error code of a session without a model.
	responseWSMissingModelCode = "response_websocket_missing_model_query"
)

// ErrResponseWSEndedBeforeModel reports a connection that ended before its first
// event, because the caller left or the gateway stops. Nobody is left to answer.
var ErrResponseWSEndedBeforeModel = errors.New("the Responses WebSocket ended before its first event")

// ResponseWSRefusal is a first event the gateway refuses. Status is the HTTP status of
// the same refusal, and Code the stable error code sent to the caller.
type ResponseWSRefusal struct {
	Status  int
	Code    string
	Message string
}

// Error returns the refusal message. It takes no parameters.
func (e *ResponseWSRefusal) Error() string { return e.Message }

// refuseResponseWSEvent builds a ResponseWSRefusal. Parameters: status, code and message
// fill its fields. Returns: the error.
func refuseResponseWSEvent(status int, code, message string) error {
	return errors.WithStack(&ResponseWSRefusal{Status: status, Code: code, Message: message})
}

// ResponseWSClient is a caller of the Responses WebSocket whose handshake named no
// model. Its socket is open before a channel is known, and its first event, which
// names the model, waits here until a provider has accepted the session. It belongs to
// the goroutine of its request until then.
type ResponseWSClient struct {
	conn *websocket.Conn
	// messageType and first are the first event as received.
	messageType int
	first       []byte
	// previousResponseID is the response that the first event continues, if any.
	previousResponseID string
	// served is set once the socket belongs to a session, or has been closed.
	served bool
}

// AcceptResponseWSClient upgrades a caller whose handshake named no model. Parameters: c
// is the authenticated handshake. Returns: the caller, or an error after the upgrader
// has answered the handshake.
func AcceptResponseWSClient(c *gin.Context) (*ResponseWSClient, error) {
	conn, err := upgradeResponseWSClient(c)
	if err != nil {
		return nil, errors.Wrap(err, "upgrade response websocket")
	}
	return &ResponseWSClient{conn: conn}, nil
}

// upgradeResponseWSClient upgrades the handshake of a Responses WebSocket. Parameters: c
// is the request. Returns: the caller's socket or the error of the upgrader. It names one
// of the subprotocols that the caller offers, as a browser requires, but never the one
// that carries an API key.
func upgradeResponseWSClient(c *gin.Context) (*websocket.Conn, error) {
	upgrader := websocket.Upgrader{
		CheckOrigin:      func(r *http.Request) bool { return true },
		Subprotocols:     NegotiateRealtimeSubprotocols(c.Request),
		HandshakeTimeout: 10 * time.Second,
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	return conn, errors.WithStack(err)
}

// ReadModel waits for the first event and returns the model it names. The event is kept
// for the session. Parameters: stop is closed when the gateway starts to shut down.
// Returns: the model exactly as the caller wrote it; a *ResponseWSRefusal for an event
// that names none or that arrives too late; or ErrResponseWSEndedBeforeModel.
func (r *ResponseWSClient) ReadModel(stop <-chan struct{}) (string, error) {
	limitMB := config.MaxRequestBodySizeMB
	if limitMB <= 0 {
		limitMB = responseWSFirstEventLimitMB
	}
	r.conn.SetReadLimit(int64(limitMB) << 20)
	if err := r.conn.SetReadDeadline(time.Now().Add(ResponseWSFirstEventTimeout)); err != nil {
		return "", errors.Wrap(err, "set the deadline of the first response websocket event")
	}
	received, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-stop:
			// A reader can only be interrupted by its deadline.
			_ = r.conn.SetReadDeadline(time.Now())
		case <-received:
		}
	}()
	messageType, frame, err := r.conn.ReadMessage()
	close(received)
	<-watched // The deadline below must be the last one that is set.
	if err != nil {
		return "", r.explainSilence(err, stop)
	}
	r.conn.SetReadLimit(0)
	if err := r.conn.SetReadDeadline(time.Time{}); err != nil {
		return "", errors.Wrap(err, "clear the deadline of the first response websocket event")
	}
	requestModel, err := responseWSFirstEventModel(frame)
	if err != nil {
		return "", err
	}
	r.messageType, r.first = messageType, frame
	r.previousResponseID = responseWSPreviousResponseID(frame)
	return requestModel, nil
}

// PreviousResponseID returns the response that the first event continues, or an empty
// string. It is a hint for the choice of the channel: the ownership is checked when the
// event is forwarded. It takes no parameters.
func (r *ResponseWSClient) PreviousResponseID() string { return r.previousResponseID }

// responseWSPreviousResponseID reads the previous_response_id of an event. Parameters:
// frame is the event, a JSON object. Returns: the id as the ownership check reads it, or
// an empty string for none and for a value that is no string.
func responseWSPreviousResponseID(frame []byte) string {
	var event map[string]json.RawMessage
	var id string
	if json.Unmarshal(frame, &event) != nil || json.Unmarshal(event["previous_response_id"], &id) != nil {
		return ""
	}
	return strings.TrimSpace(id)
}

// explainSilence classifies the failure to read the first event. Parameters: err is the
// failure of the reader and stop is closed when the gateway starts to shut down.
// Returns: an error as described for ReadModel.
func (r *ResponseWSClient) explainSilence(err error, stop <-chan struct{}) error {
	select {
	case <-stop:
		r.close(websocket.CloseGoingAway, responseWSStoppingCode)
		return errors.WithStack(ErrResponseWSEndedBeforeModel)
	default:
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return refuseResponseWSEvent(http.StatusRequestTimeout, "first_event_timeout",
			"no response.create event arrived in time; open a new connection when a request is ready")
	}
	if errors.Is(err, websocket.ErrReadLimit) {
		// The reader has answered with status 1009. The rest of the event is read for a
		// moment, because closing with unread input would discard that answer.
		if r.conn.SetReadDeadline(time.Now().Add(responseWSCloseWait)) == nil {
			_, _ = io.Copy(io.Discard, r.conn.NetConn())
		}
	}
	return errors.Wrapf(ErrResponseWSEndedBeforeModel, "read the first event: %v", err)
}

// responseWSFirstEventModel returns the model of a first event. It must be an
// unambiguous response.create, because the channel, the price and the permission of the
// whole connection follow from that name. Parameters: frame is the event. Returns: the
// model or a *ResponseWSRefusal.
func responseWSFirstEventModel(frame []byte) (string, error) {
	invalid := func(message string) error {
		return refuseResponseWSEvent(http.StatusBadRequest, "invalid_first_event", message)
	}
	var event struct {
		Type  json.RawMessage `json:"type"`
		Model json.RawMessage `json:"model"`
	}
	if err := json.Unmarshal(frame, &event); err != nil {
		return "", invalid("the first event must be a JSON object of type response.create")
	}
	if err := validateWSFrameGuardedKeys(frame, "type", "model"); err != nil {
		return "", invalid("the first event names type or model ambiguously")
	}
	var eventType string
	if err := json.Unmarshal(event.Type, &eventType); err != nil || eventType != "response.create" {
		return "", invalid("the first event must be response.create")
	}
	var requestModel string
	if len(event.Model) > 0 {
		if err := json.Unmarshal(event.Model, &requestModel); err != nil {
			return "", invalid("model must be a string")
		}
	}
	switch strings.TrimSpace(requestModel) {
	case "":
		return "", refuseResponseWSEvent(http.StatusBadRequest, responseWSMissingModelCode,
			"name the model in the first response.create event or in the `model` query parameter")
	case requestModel:
		return requestModel, nil
	default:
		// Never authorize, route or price another name than the one that is forwarded.
		return "", invalid("model must not contain leading or trailing whitespace")
	}
}

// Hold keeps the caller for the relay of its request, which may try several channels.
// Parameters: c is the request.
func (r *ResponseWSClient) Hold(c *gin.Context) { c.Set(ctxkey.ResponseWSClient, r) }

// HeldResponseWSClient returns the caller of a Responses WebSocket that is connected but
// not served yet. Parameters: c is the request. Returns: the caller, or nil when the
// request has none or its session has started.
func HeldResponseWSClient(c *gin.Context) *ResponseWSClient {
	value, _ := c.Get(ctxkey.ResponseWSClient)
	if held, ok := value.(*ResponseWSClient); ok && !held.served {
		return held
	}
	return nil
}

// socket returns the caller's socket. Parameters: c is the request, which is upgraded
// when r is nil. Returns: the socket or the error of the upgrader.
func (r *ResponseWSClient) socket(c *gin.Context) (*websocket.Conn, error) {
	if r != nil {
		return r.conn, nil
	}
	return upgradeResponseWSClient(c)
}

// serve hands the socket over to a session, which closes it. It does nothing for a nil
// caller.
func (r *ResponseWSClient) serve() {
	if r != nil {
		r.served = true
	}
}

// waiting reports whether the caller is still connected for another attempt. It is false
// for a nil caller.
func (r *ResponseWSClient) waiting() bool { return r != nil && !r.served }

// next returns the next frame of a caller: first the held event, then what its socket
// delivers. Parameters: conn is the socket of a caller that may be nil. Returns: as
// websocket.Conn.ReadMessage.
func (r *ResponseWSClient) next(conn *websocket.Conn) (int, []byte, error) {
	if r != nil && r.first != nil {
		frame := r.first
		r.first = nil
		return r.messageType, frame, nil
	}
	messageType, frame, err := conn.ReadMessage()
	return messageType, frame, errors.WithStack(err)
}

// Refuse answers the request with an error event and closes the socket. Parameters:
// status is the HTTP status of the same refusal and failure its body. It does nothing
// once a session has taken over or the socket is closed.
func (r *ResponseWSClient) Refuse(status int, failure rmodel.Error) {
	if r.served {
		return
	}
	event, err := json.Marshal(struct {
		Type   string       `json:"type"`
		Status int          `json:"status"`
		Error  rmodel.Error `json:"error"`
	}{Type: "error", Status: status, Error: failure})
	if err == nil {
		// A failed write means that the caller has left.
		_ = r.conn.SetWriteDeadline(time.Now().Add(responseWSRefusalTimeout))
		_ = r.conn.WriteMessage(websocket.TextMessage, event)
	}
	reason, _ := failure.Code.(string)
	r.close(responseWSRefusalCloseCode(status), reason)
}

// responseWSRefusalCloseCode returns the close status of a refusal. Parameters: status is
// its HTTP status. Returns: try again later for a condition that can pass, otherwise a
// policy violation or an internal error.
func responseWSRefusalCloseCode(status int) int {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return websocket.CloseTryAgainLater
	}
	if status >= http.StatusInternalServerError {
		return websocket.CloseInternalServerErr
	}
	return websocket.ClosePolicyViolation
}

// Close closes a socket that no session has taken over. It may be called more than once.
func (r *ResponseWSClient) Close() {
	if !r.served {
		r.served = true
		_ = r.conn.Close()
	}
}

// close sends a close frame and closes the socket. Parameters: code and reason fill the
// frame.
func (r *ResponseWSClient) close(code int, reason string) {
	defer r.Close()
	if len(reason) > 120 {
		reason = reason[:120] // A close frame carries at most 123 bytes.
	}
	deadline := time.Now().Add(responseWSCloseWait)
	if err := r.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), deadline); err == nil {
		awaitResponseWSClose(r.conn, deadline)
	}
}

// awaitResponseWSClose waits briefly until the caller has answered a close frame:
// closing a socket with unread input would discard output the caller has not read yet.
// Parameters: conn is the caller's socket and deadline ends the wait.
func awaitResponseWSClose(conn *websocket.Conn, deadline time.Time) {
	for conn.SetReadDeadline(deadline) == nil {
		if _, _, err := conn.NextReader(); err != nil {
			return
		}
	}
}
