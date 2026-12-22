package openai

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/realtime"
)

// Client-facing codes of a session that the gateway ends itself.
const (
	realtimeQuotaCode    = "insufficient_quota"
	realtimeShutdownCode = "gateway_shutdown"
	realtimeUnpricedCode = "unpriced_audio"
	realtimeCapacityCode = "realtime_billing_capacity"
	// providerLostCode and providerLostText tell the caller that the provider fell silent
	// or its connection broke without a close.
	providerLostCode = "upstream_connection_lost"
	providerLostText = "the provider connection was lost"
)

// RealtimeSessionControl is what the gateway adds to one Realtime session. The zero
// value relays a session without a budget until one side leaves.
type RealtimeSessionControl struct {
	// Stopping closes when this instance shuts down; the session then ends so that its
	// usage is settled before the process exits. Nil never stops it.
	Stopping <-chan struct{}
	// Budget funds a session that is billed by audio duration before its audio is
	// forwarded. Nil means the session is billed by tokens.
	Budget realtime.DurationBudget
	// Link bounds the silence of the provider connection; the zero value selects the
	// defaults.
	Link providerlink.Timings
}

// SetRealtimeSessionControl attaches the controller's session control. Parameters: c is
// the request context and control the shutdown signal and budget. Returns: none.
func SetRealtimeSessionControl(c *gin.Context, control RealtimeSessionControl) {
	c.Set(ctxkey.RealtimeSessionControl, control)
}

// GetRealtimeSessionControl returns the attached session control, or the zero value.
// Parameters: c is the request context.
func GetRealtimeSessionControl(c *gin.Context) RealtimeSessionControl {
	value, _ := c.Get(ctxkey.RealtimeSessionControl)
	control, _ := value.(RealtimeSessionControl)
	return control
}

// realtimeClient serializes the frames written to a caller. Both relay directions write
// to it: provider events from one, the gateway's own errors from the other.
type realtimeClient struct {
	mu   sync.Mutex
	conn *websocket.Conn
	// rewrite adjusts a data frame before it is written; nil leaves it as it is.
	rewrite func([]byte) []byte
	// gone is set once the session is over for the caller. Its frames are then dropped.
	gone atomic.Bool
}

// leave drops every later data frame. It takes no parameters and returns nothing.
func (w *realtimeClient) leave() { w.gone.Store(true) }

// WriteMessage writes one data frame, or drops it when the caller left. Parameters: kind
// and message are the frame. Returns: the write error.
func (w *realtimeClient) WriteMessage(kind int, message []byte) error {
	if w.gone.Load() {
		return nil
	}
	if w.rewrite != nil && kind == websocket.TextMessage {
		message = w.rewrite(message)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.conn.WriteMessage(kind, message); err != nil && !w.gone.Load() {
		return errors.Wrap(err, "write to the realtime caller")
	}
	return nil
}

// sendError writes an error event in the provider's shape. Parameters: code and message
// describe it. Returns: none; a failed write means the caller already left.
func (w *realtimeClient) sendError(code, message string) {
	event, err := json.Marshal(wsErrorEvent{Type: "error", Error: wsErrorEventBody{
		Type: "invalid_request_error", Code: code, Message: message}})
	if err != nil {
		event = []byte(`{"type":"error"}`)
	}
	_ = w.WriteMessage(websocket.TextMessage, event)
}

// close sends a close frame. Parameters: code is the close status and reason its text.
// Returns: none; a failed write means the caller already left.
func (w *realtimeClient) close(code int, reason string) {
	_ = w.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
}

// budgetStop describes to the caller why a session ends when its audio cannot be
// funded or its responses cannot be followed. Parameters: err is the refusal. Returns:
// the stop reason.
func budgetStop(err error) *LiveStop {
	if errors.Is(err, realtime.ErrLedgerLimit) {
		return &LiveStop{Code: realtimeCapacityCode, Message: "too many responses are waiting for the provider; the session is ending"}
	}
	if errors.Is(err, realtime.ErrUnpriceableInput) {
		return &LiveStop{Code: realtimeUnpricedCode, Message: "this audio has no price on the selected channel; ask the gateway operator to configure audio.usd_per_second for the model"}
	}
	return &LiveStop{Code: realtimeQuotaCode, Message: "the remaining quota does not cover more audio; the session is ending"}
}
