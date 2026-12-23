package openai

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"

	rmodel "github.com/Laisky/one-api/relay/model"
)

// missingResponseReceiptReason labels a session in which dispatched work ended
// without an authoritative usage receipt.
const missingResponseReceiptReason = "response_stream_incomplete_or_missing_receipt"

// ResponseAPIWSTurnOutcome reports how one response.create of a session ended.
type ResponseAPIWSTurnOutcome struct {
	// Turn counts the dispatched creates of the session from 1. It is 0 for a
	// receipt that no create of the session accounts for.
	Turn int64
	// ResponseID is the provider's response ID, empty when no response started.
	ResponseID string
	// Receipt is the usage of the finished response. It is nil when the provider
	// did no work, because it refused the create or never received it.
	Receipt *rmodel.UsageReceipt
}

// responseAPIWSTurn is a dispatched response.create without a receipt.
type responseAPIWSTurn struct {
	number int64
	// tier is the service_tier the frame states, empty when it states none.
	tier string
	// responseID is set once the provider reports that the response started.
	responseID string
	// ended is set when the response finished without usage, so that no receipt
	// will follow.
	ended bool
}

// isResponseAPIWSTerminalReceipt requires a terminal event and a compatible
// terminal status before usage or ownership can become authoritative. Omitted
// status remains compatible with legacy terminal receipts and existing bridges.
func isResponseAPIWSTerminalReceipt(eventType, status string) bool {
	status = strings.ToLower(strings.TrimSpace(status))
	return isTerminalStreamEventType(eventType) &&
		(status == "" || isTerminalResponseStatus(status))
}

// isTerminalResponseStatus reports whether a response status indicates the response lifecycle is over.
func isTerminalResponseStatus(status string) bool {
	switch status {
	case "completed", "failed", "incomplete", "cancelled":
		return true
	}
	return false
}

// isTerminalStreamEventType reports whether a stream event type indicates the response lifecycle is over.
func isTerminalStreamEventType(eventType string) bool {
	switch strings.ToLower(eventType) {
	case "response.completed", "response.failed", "response.incomplete", "response.cancelled":
		return true
	}
	return false
}

// responseAPIWSUsageCollector turns every finished response of a session into one
// priced receipt, and tracks unfinished responses separately from IDs whose
// terminal receipts have already contributed measured usage.
type responseAPIWSUsageCollector struct {
	usage   *rmodel.Usage
	counted map[string]struct{}
	pending map[string]struct{}
	// refused counts creates the provider rejected before starting a response.
	refused int64
	// onOutcome, when set, receives each outcome in the order it becomes known.
	onOutcome func(ResponseAPIWSTurnOutcome)

	// mu guards the turns, which the client reader opens and the upstream reader
	// closes.
	mu         sync.Mutex
	dispatched int64
	turns      []*responseAPIWSTurn
	// refusing is set when the session takes no more turns.
	refusing bool
	// inTransit counts the frames that are being forwarded in either direction. A
	// session is not idle before a create in progress has opened its turn, nor
	// before the caller has received the event that ended the last one.
	inTransit int
	// idle, when set, is closed as soon as no open turn can still report.
	idle chan struct{}
}

// refuseTurns stops the admission of new turns. A create that began before stays
// admitted and is waited for like every open turn.
func (c *responseAPIWSUsageCollector) refuseTurns() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refusing = true
}

// forwarding marks one frame as being forwarded until forwarded is called. Returns:
// whether the session still takes new turns.
func (c *responseAPIWSUsageCollector) forwarding() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inTransit++
	return !c.refusing
}

// forwarded ends one call of forwarding, whether or not the frame was passed on.
func (c *responseAPIWSUsageCollector) forwarded() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inTransit--
	c.signalIdle()
}

// open registers a response.create that is about to be dispatched, so its events
// cannot arrive before it is known. Parameters: tier is the service_tier the frame
// states. Returns: the turn.
func (c *responseAPIWSUsageCollector) open(tier string) *responseAPIWSTurn {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dispatched++
	turn := &responseAPIWSTurn{number: c.dispatched, tier: tier}
	c.turns = append(c.turns, turn)
	return turn
}

// abandon closes a turn whose frame could not be sent, so nothing is owed for it.
// Parameters: turn is the result of open.
func (c *responseAPIWSUsageCollector) abandon(turn *responseAPIWSTurn) {
	if closed := c.take(func(open *responseAPIWSTurn) bool { return open == turn }); closed != nil {
		c.report(ResponseAPIWSTurnOutcome{Turn: closed.number})
	}
}

// take removes and returns the oldest open turn that match accepts, or nil. A
// session answers its creates in order, so the oldest turn is the one an event
// without a response ID refers to.
func (c *responseAPIWSUsageCollector) take(match func(*responseAPIWSTurn) bool) *responseAPIWSTurn {
	c.mu.Lock()
	defer c.mu.Unlock()
	for index, turn := range c.turns {
		if match(turn) {
			c.turns = append(c.turns[:index:index], c.turns[index+1:]...)
			c.signalIdle()
			return turn
		}
	}
	return nil
}

// start records that the provider began response id for the oldest create that has
// none yet. Repeated events of one response change nothing.
func (c *responseAPIWSUsageCollector) start(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, turn := range c.turns {
		if turn.responseID == id {
			return
		}
		if turn.responseID == "" {
			turn.responseID = id
			return
		}
	}
}

// end records that response id finished without usage. Its turn stays open, because
// what it cost is unknown, but nobody needs to wait for it any longer.
func (c *responseAPIWSUsageCollector) end(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, turn := range c.turns {
		if turn.responseID == id {
			turn.ended = true
		}
	}
	c.signalIdle()
}

// settled returns a channel that is closed once no open turn can still report its
// receipt. Call it once, after the caller's side has ended or refuseTurns.
func (c *responseAPIWSUsageCollector) settled() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	idle := make(chan struct{})
	c.idle = idle
	c.signalIdle()
	return idle
}

// signalIdle closes idle when no frame is being forwarded and every open turn has
// ended. The caller holds mu.
func (c *responseAPIWSUsageCollector) signalIdle() {
	if c.idle == nil || c.inTransit > 0 || slices.ContainsFunc(c.turns, func(turn *responseAPIWSTurn) bool { return !turn.ended }) {
		return
	}
	close(c.idle)
	c.idle = nil
}

// report passes outcome to the session's observer, if any.
func (c *responseAPIWSUsageCollector) report(outcome ResponseAPIWSTurnOutcome) {
	if c.onOutcome != nil {
		c.onOutcome(outcome)
	}
}

// collect records qualified terminal usage once, retaining per-ID uncertainty
// until that same response produces a terminal usage receipt. Parameters: msg is
// one provider event.
func (c *responseAPIWSUsageCollector) collect(msg []byte) {
	var event responseAPIWebSocketEvent
	if err := json.Unmarshal(msg, &event); err != nil {
		return
	}
	if event.Response == nil || event.Response.ID == "" {
		if event.Type == "error" && event.Status >= http.StatusBadRequest {
			c.refuse()
		}
		return
	}
	id := event.Response.ID
	if _, exists := c.counted[id]; exists {
		return
	}
	if c.counted == nil {
		c.counted = make(map[string]struct{})
	}
	terminal := isResponseAPIWSTerminalReceipt(event.Type, event.Response.Status)
	if terminal && event.Response.Usage != nil {
		c.counted[id] = struct{}{}
		delete(c.pending, id)
		c.add(event.Response.Usage.ToModelUsage())
		c.settle(id, event.Response)
		return
	}
	c.start(id)
	if terminal {
		c.end(id)
	}
	if c.pending == nil {
		c.pending = make(map[string]struct{})
	}
	c.pending[id] = struct{}{}
}

// add sums the usage of a finished response. Parameters: receipt is its usage.
func (c *responseAPIWSUsageCollector) add(receipt *rmodel.Usage) {
	total := receipt.TotalTokens
	if total == 0 {
		total = receipt.PromptTokens + receipt.CompletionTokens
	}
	c.usage.PromptTokens += receipt.PromptTokens
	c.usage.CompletionTokens += receipt.CompletionTokens
	c.usage.TotalTokens += total
	c.usage.CacheWrite5mTokens += receipt.CacheWrite5mTokens
	c.usage.CacheWrite1hTokens += receipt.CacheWrite1hTokens
	c.usage.CacheWrite12hTokens += receipt.CacheWrite12hTokens
	if details := receipt.PromptTokensDetails; details != nil && details.CachedTokens > 0 {
		if c.usage.PromptTokensDetails == nil {
			c.usage.PromptTokensDetails = &rmodel.UsagePromptTokensDetails{}
		}
		c.usage.PromptTokensDetails.CachedTokens += details.CachedTokens
	}
	if details := receipt.CompletionTokensDetails; details != nil && details.ReasoningTokens > 0 {
		if c.usage.CompletionTokensDetails == nil {
			c.usage.CompletionTokensDetails = &rmodel.UsageCompletionTokensDetails{}
		}
		c.usage.CompletionTokensDetails.ReasoningTokens += details.ReasoningTokens
	}
}

// settle appends the receipt of a finished response, priced by the tier the
// provider reports or, without a report, by the tier its create stated. A response
// no create accounts for may have used any tier. Parameters: id is the response ID
// and response the terminal event's response.
func (c *responseAPIWSUsageCollector) settle(id string, response *responseAPIEventResponse) {
	turn := c.take(func(open *responseAPIWSTurn) bool { return open.responseID == id })
	if turn == nil {
		turn = c.take(func(open *responseAPIWSTurn) bool { return open.responseID == "" })
	}
	outcome := ResponseAPIWSTurnOutcome{ResponseID: id}
	requested := serviceTierAuto
	if turn != nil {
		outcome.Turn, requested = turn.number, turn.tier
	}
	receipt := response.Usage.SettlementReceipt(response.ServiceTier, requested)
	if response.Model != "" {
		receipt.Answering = &rmodel.AnsweringModels{Served: []string{response.Model}}
	}
	c.usage.SettlementReceipts = append(c.usage.SettlementReceipts, receipt)
	outcome.Receipt = &receipt
	c.report(outcome)
}

// refuse closes the oldest create that has not started, because the provider
// answered it with an error instead of a response. An error that interrupts a
// started response leaves that response unfinished.
func (c *responseAPIWSUsageCollector) refuse() {
	if turn := c.take(func(open *responseAPIWSTurn) bool { return open.responseID == "" }); turn != nil {
		c.refused++
		c.report(ResponseAPIWSTurnOutcome{Turn: turn.number})
	}
}

// finish preserves the reservation when any observed response still lacks an
// authoritative usage receipt, even if a different response completed. The
// parameter dispatchedCreates is the number of response.create frames forwarded
// upstream: when it exceeds the measured terminal receipts, some dispatched work
// ended without any receipt (for example the provider closed before emitting a
// response ID), so the usage is labelled as an estimate instead of refunding.
// Creates the provider refused before starting are not missing receipts.
// It must be called only after both proxy legs have drained.
func (c *responseAPIWSUsageCollector) finish(dispatchedCreates int64) {
	if len(c.pending) > 0 || len(c.turns) > 0 || dispatchedCreates-c.refused > int64(len(c.counted)) {
		c.usage.BillingEstimateReason = missingResponseReceiptReason
	}
}

// isResponseCreateFrame reports whether msg is a response.create client event.
// The parameter msg is the forwarded client frame. Malformed frames return false.
func isResponseCreateFrame(msg []byte) bool {
	var event struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(msg, &event) == nil && event.Type == "response.create"
}
