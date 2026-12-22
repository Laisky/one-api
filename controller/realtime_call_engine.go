package controller

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/meta"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// realtimeCallNoun names a Realtime call in messages to the caller.
const realtimeCallNoun = "Realtime call"

// realtimeCallTimings bounds the accounting of one Realtime call.
type realtimeCallTimings struct {
	// Lifetime is the longest call, which is also the provider's documented limit.
	Lifetime time.Duration
	// Unseen is the longest unobserved period in which no complete response fits, so
	// nothing is charged for it. Opening is the same for the start of an accepted call,
	// whose caller has to speak first.
	Unseen, Opening time.Duration
	// Spacing is the shortest assumed distance between two unobserved responses.
	Spacing time.Duration
	// Handover is how long a stopping gateway tries to end its calls before it leaves
	// them to another instance.
	Handover time.Duration
	Sideband openai.RealtimeCallTimings
}

// defaultRealtimeCallTimings returns the production bounds. It takes no parameters.
func defaultRealtimeCallTimings() realtimeCallTimings {
	return realtimeCallTimings{Lifetime: time.Hour, Unseen: time.Second, Opening: 2 * time.Second, Spacing: 10 * time.Second,
		Handover: 12 * time.Second, Sideband: openai.DefaultRealtimeCallTimings()}
}

// realtimeCallEngine is the accounting of one Realtime call whose media bypasses the
// gateway. It meters the provider's events, keeps the reservation one response ahead of
// the cost, stores its evidence under a fenced lease and settles exactly once. It
// implements openai.RealtimeCallControl.
type realtimeCallEngine struct {
	liveHold
	pricing quotautil.ComputeInput
	// estimate is the conservative price of one response without usage.
	estimate int64

	// The hold's mutex guards every field below.
	ledger *realtime.CallLedger
	// gapStart is the instant from which events may have been missed, zero while the call
	// is observed. gapResponses were already assumed for that period, and gapAllowed is
	// how long it may last without any.
	gapStart     time.Time
	gapResponses int
	gapAllowed   time.Duration

	// confirmed is closed once the gateway observes the call, and done when it has
	// finished with it.
	confirmOnce     sync.Once
	confirmed, done chan struct{}
}

// newRealtimeCallEngine prepares the accounting of a call. Parameters: ctx is detached and
// carries the logger, lg logs, relayMeta is the route, pricing the session's prices,
// record its row and ledger its evidence. Returns: the engine.
func newRealtimeCallEngine(ctx context.Context, lg glog.Logger, relayMeta *meta.Meta, pricing quotautil.ComputeInput, record model.LiveSession, ledger *realtime.CallLedger) *realtimeCallEngine {
	e := &realtimeCallEngine{pricing: pricing, estimate: record.InitialQuota, ledger: ledger,
		confirmed: make(chan struct{}), done: make(chan struct{})}
	e.initHold(ctx, lg, realtimeCallNoun, relayMeta, record)
	e.gapAllowed = e.timings.Call.Unseen
	return e
}

// realtimeCallOptions describes how a call is metered. Parameters: pricing holds its
// prices and transcription marks a call that only transcribes. Returns: the options.
func realtimeCallOptions(pricing quotautil.ComputeInput, transcription bool) realtime.CallOptions {
	perSecond, unpriced := priceRealtimeRecord(pricing, realtime.Record{Duration: true, Seconds: 3600}, 1)
	return realtime.CallOptions{Model: pricing.ModelName, Transcription: transcription,
		PerSecond: transcription && perSecond > 0 && !unpriced,
		Dearer: func(record realtime.Record, a, b string) string {
			price := func(name string) (int64, bool) {
				record.Model = name
				// The factor keeps receipts apart that cost less than one unit.
				quota, unpriced := priceRealtimeRecord(pricing, record, 1e6)
				return quota, !unpriced
			}
			first, firstPriced := price(a)
			second, secondPriced := price(b)
			if secondPriced && (!firstPriced || second > first) {
				return b
			}
			return a
		}}
}

// realtimeCallEstimate returns the conservative price of one response, which is also the
// reservation of a new call. Parameters: relayMeta is the route, pricing the prices and
// options the metering.
func realtimeCallEstimate(relayMeta *meta.Meta, pricing quotautil.ComputeInput, options realtime.CallOptions) (int64, error) {
	if options.PerSecond {
		quota, _ := priceRealtimeRecord(pricing, realtime.Record{Duration: true, Seconds: realtimePreConsumeSeconds}, pricing.GroupRatio)
		return quota, nil
	}
	return estimateRealtimeSessionReservation(relayMeta, pricing.ModelRatio, pricing.GroupRatio, pricing.ChannelModelConfigs, pricing.PricingAdaptor)
}

// Expiry returns the latest instant at which the provider lets the call run. It takes no
// parameters.
func (e *realtimeCallEngine) Expiry() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.expiryLocked()
}

// expiryLocked is Expiry for a caller that holds e.mu.
func (e *realtimeCallEngine) expiryLocked() time.Time {
	if expires := e.ledger.ExpiresAt(); expires > 0 {
		return time.Unix(expires, 0).UTC()
	}
	return e.started.Add(e.timings.Call.Lifetime + liveExpiryMargin)
}

// Probe returns the first question on a new connection. It takes no parameters.
func (e *realtimeCallEngine) Probe() []byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.probeLocked(true)
}

// probeLocked returns an update that changes nothing, which the provider answers with the
// complete session. Parameters: first marks the first one on a connection; the caller
// holds e.mu. Returns: the event, or nil while an answer is due.
func (e *realtimeCallEngine) probeLocked(first bool) []byte {
	if !e.ledger.Probing(first) {
		return nil
	}
	if e.ledger.Transcription() {
		return []byte(`{"type":"session.update","session":{"type":"transcription"}}`)
	}
	return []byte(`{"type":"session.update","session":{"type":"realtime"}}`)
}

// Observe meters one provider event, then funds and stores what it changed. Parameters:
// message is the event. Returns: whether it states the session and an event to send.
func (e *realtimeCallEngine) Observe(message []byte) (bool, []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	progress, err := e.ledger.Observe(message, now)
	if errors.Is(err, realtime.ErrLedgerLimit) {
		e.Stop(&openai.LiveStop{Code: "realtime_billing_capacity", Message: "the Realtime call reached the gateway's billing capacity"})
	} else if err != nil {
		e.lg.Warn("realtime call usage needs reconciliation", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
	}
	if tool := e.ledger.UnpricedTool(); tool != "" && e.pricing.GroupRatio != 0 {
		e.Stop(&openai.LiveStop{Code: "unpriced_tool", Message: "a Realtime call can use tools of the types function and mcp only"})
	}
	if progress.Changed {
		e.fundLocked(now)
		e.checkpointLocked(now)
	}
	var question []byte
	if progress.Probe {
		question = e.probeLocked(false)
	}
	return progress.Confirmed, question
}

// Busy reports whether the provider still owes final usage. It takes no parameters.
func (e *realtimeCallEngine) Busy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ledger.Busy()
}

// Unobservable ends a call that the gateway can no longer meter. It takes no parameters.
func (e *realtimeCallEngine) Unobservable() {
	e.Stop(&openai.LiveStop{Code: "metering_lost", Message: "the gateway lost its connection to the Realtime call"})
}

// Attached marks the start of an observed period and charges the period before it. It
// takes no parameters.
func (e *realtimeCallEngine) Attached() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if e.accountGapLocked(now) {
		e.fundLocked(now)
		e.checkpointLocked(now)
	}
	e.gapStart, e.gapResponses, e.gapAllowed = time.Time{}, 0, e.timings.Call.Unseen
	e.confirmOnce.Do(func() { close(e.confirmed) })
}

// Detached marks the end of an observed period. Parameters: since is the instant from
// which events may have been missed. Returns: none.
func (e *realtimeCallEngine) Detached(since time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.unobservedLocked(since, e.timings.Call.Unseen)
}

// unobservedLocked starts an unobserved period unless one is open. Parameters: since is its
// start and allowed how long it may last without a charge; the caller holds e.mu. Returns:
// none.
func (e *realtimeCallEngine) unobservedLocked(since time.Time, allowed time.Duration) {
	if e.gapStart.IsZero() {
		e.gapStart, e.gapResponses, e.gapAllowed = since, 0, allowed
		e.ledger.Disconnected()
	}
}

// accountGapLocked charges the open unobserved period as if it ended at now. No document
// says that the provider repeats missed events, so the period is filled with as many
// responses as fit, each as large as the largest one seen. Parameters: now ends the
// period; the caller holds e.mu. Returns: whether anything was added.
func (e *realtimeCallEngine) accountGapLocked(now time.Time) bool {
	if e.gapStart.IsZero() {
		return false
	}
	if expiry := e.expiryLocked(); now.After(expiry) {
		now = expiry
	}
	gap := now.Sub(e.gapStart)
	if gap <= e.gapAllowed {
		return false
	}
	added := e.responsesInLocked(gap) - e.gapResponses
	if added <= 0 {
		return false
	}
	e.ledger.AssumeResponses(added)
	e.gapResponses += added
	return true
}

// responsesInLocked returns how many estimates cover an unobserved period: one for the
// speech that fits into every two minutes, or more when responses as large as the largest
// one seen cost more. Parameters: gap is the period; the caller holds e.mu.
func (e *realtimeCallEngine) responsesInLocked(gap time.Duration) int {
	count := math.Ceil(gap.Seconds() / realtimePreConsumeSeconds)
	if largest, seen := e.ledger.Largest(); seen && e.estimate > 0 {
		cost, _ := priceRealtimeRecord(e.pricing, largest, e.pricing.GroupRatio)
		count = max(count, math.Ceil(math.Ceil(gap.Seconds()/e.timings.Call.Spacing.Seconds())*float64(cost)/float64(e.estimate)))
	}
	return int(min(count, realtime.MaxPendingResponses))
}

// realtimeCallQuote is the price of a call up to one instant.
type realtimeCallQuote struct {
	result   quotautil.ComputeResult
	metadata model.LogMetadata
	total    int64
}

// quoteLocked prices the call as if it ended at end. Parameters: end is the assumed end and
// orderly tells whether the provider had said everything by then; the caller holds e.mu.
// Returns: the price.
func (e *realtimeCallEngine) quoteLocked(end time.Time, orderly bool) realtimeCallQuote {
	input := e.pricing
	input.Usage = openai.RealtimeLedgerUsage(e.ledger.Final(end, orderly))
	result, metadata := prepareRealtimeReceiptSettlement(input, e.estimate, e.lg)
	return realtimeCallQuote{result: result, metadata: metadata, total: saturatingAdd(result.TotalQuota, e.ledger.Carried())}
}

// beat funds and stores the call and bounds its duration. Parameters: now is the tick time.
// Returns: none.
func (e *realtimeCallEngine) beat(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if now.Sub(e.started) >= e.timings.Call.Lifetime {
		e.Stop(&openai.LiveStop{Code: "session_lifetime_exceeded", Message: "the Realtime call reached its maximum duration"})
	}
	e.accountGapLocked(now)
	e.fundLocked(now)
	e.checkpointLocked(now)
}

// fundLocked keeps the reservation one response ahead of the cost, because the provider
// starts responses by itself. Parameters: now is the current time; the caller holds e.mu.
// Returns: none; a call that cannot be funded is stopped.
func (e *realtimeCallEngine) fundLocked(now time.Time) {
	if e.isStopping() {
		// Settlement charges what the end of the call still costs.
		return
	}
	owed := e.quoteLocked(now, true).total
	e.coverLocked(saturatingAdd(owed, e.estimate), func() int64 { return e.estimate }, func() int64 { return owed })
}

// checkpointLocked stores the evidence and renews the lease. Parameters: now is the current
// time; the caller holds e.mu. Returns: none; a failed write is retried by the next
// heartbeat.
func (e *realtimeCallEngine) checkpointLocked(now time.Time) {
	if e.isLost() {
		return
	}
	state, err := e.ledger.Export()
	if err != nil {
		e.lg.Error("realtime call state cannot be exported", zap.String("live_session_id", e.id), zap.Error(err))
		return
	}
	if len(state) > model.MaxLiveSessionLedgerState {
		e.Stop(&openai.LiveStop{Code: "realtime_billing_capacity", Message: "the Realtime call reached the gateway's billing capacity"})
	}
	e.persistLocked(state, e.quoteLocked(now, true).total, e.ledger.ExpiresAt())
}

// realtimeCallJoin tells who can use a call that is about to be monitored.
type realtimeCallJoin struct {
	// known marks a call that a gateway observed before.
	known bool
	// unjoined marks a call that nobody can join before the gateway observes it, because
	// the caller has no answer yet.
	unjoined bool
}

// startMonitor follows the call until it ends. Parameters: join describes it. Returns:
// immediately; shutdown joins the monitor.
func (e *realtimeCallEngine) startMonitor(join realtimeCallJoin) {
	model.StartBackgroundWorker(liveSessionLifecycleContext(), func(lifecycle context.Context) { e.monitor(lifecycle, join) })
}

// monitor meters and controls the call through its server-side connection, then settles it
// or leaves it to another instance. Parameters: lifecycle is cancelled at shutdown and join
// describes the call. Returns: when this instance has finished with the call.
func (e *realtimeCallEngine) monitor(lifecycle context.Context, join realtimeCallJoin) {
	defer close(e.done)
	// The new owner of an adopted call follows it, so nothing may be sent any more.
	ctx, cancel := context.WithCancel(e.owned)
	defer cancel()
	go e.leave(ctx, lifecycle, cancel)
	e.startBeats(e.beat)
	target, err := openai.RealtimeCallTargetFromMeta(e.meta)
	if err != nil {
		// The channel changed since the call started: it can be neither observed nor ended.
		e.lg.Error("realtime call channel is unusable", zap.String("live_session_id", e.id), zap.Error(err))
		e.settle(openai.RealtimeCallEnd{At: e.Expiry()})
		return
	}
	end := openai.RunRealtimeCall(ctx, e.lg, openai.RealtimeCallRun{Target: target, CallID: e.record.ProviderSessionID, Control: e,
		Timings: e.timings.Call.Sideband, Known: join.known, Unjoined: join.unjoined})
	observed := false
	select {
	case <-e.confirmed:
		observed = true
	default:
	}
	switch {
	case e.isLost():
		// Another instance adopted the call and settles it.
		e.haltHeartbeat()
	case join.unjoined && !observed:
		e.settleUnjoined()
	case end.At.IsZero():
		e.detach()
	default:
		e.settle(end)
	}
}

// leave ends the monitoring at shutdown, after an attempt to end the call. Parameters:
// ctx is the monitor's, lifecycle is cancelled at shutdown and cancel stops the monitor.
// Returns: when ctx ends.
func (e *realtimeCallEngine) leave(ctx, lifecycle context.Context, cancel context.CancelFunc) {
	defer cancel()
	select {
	case <-ctx.Done():
		return
	case <-lifecycle.Done():
	}
	e.Stop(&openai.LiveStop{Code: liveStoppingCode, Message: "the gateway is restarting; start a new Realtime call"})
	select {
	case <-ctx.Done():
	case <-time.After(e.timings.Call.Handover):
	}
}

// detach leaves a call that may still run to the next instance. It takes no parameters.
func (e *realtimeCallEngine) detach() {
	e.haltHeartbeat()
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	e.accountGapLocked(now)
	e.checkpointLocked(now)
	e.releaseLocked()
}

// settleUnjoined charges one estimate for a call that may exist but whose answer never
// reached the caller, so that nobody can have joined it. It takes no parameters.
func (e *realtimeCallEngine) settleUnjoined() {
	e.mu.Lock()
	e.gapStart = time.Time{}
	e.ledger.AssumeResponses(1)
	e.mu.Unlock()
	e.settle(openai.RealtimeCallEnd{At: e.started.Add(realtimePreConsumeSeconds * time.Second), Orderly: true})
}

// settle charges the finished call exactly once and closes its row. Parameters: end is the
// end of the call. Returns: none; a settlement that cannot be written now is repeated by
// recovery.
func (e *realtimeCallEngine) settle(end openai.RealtimeCallEnd) {
	e.haltHeartbeat()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.isLost() {
		return
	}
	e.accountGapLocked(end.At)
	if !e.gapStart.IsZero() && end.At.Sub(e.gapStart) <= e.gapAllowed {
		// A heartbeat assumed responses while it was still unknown that the call was over.
		// What was already running or due when the connection ended stays charged.
		e.ledger.ForgetResponses(e.gapResponses)
	}
	e.finishing = true
	quote := e.quoteLocked(end.At, end.Orderly)
	evidence, err := e.ledger.Export()
	if err != nil {
		e.lg.Error("realtime call final state cannot be exported", zap.String("live_session_id", e.id), zap.Error(err))
	}
	if !e.commitLocked(model.LiveSessionSettled, quote.total, evidence, e.settlementDetailLocked(quote, end.At)) {
		return
	}
	e.lg.Info("realtime call settled", zap.String("live_session_id", e.id), zap.Int64("quota", quote.total),
		zap.Int64("reserved_quota", e.reserved), zap.Int("unobserved_responses", e.ledger.Unobserved()),
		zap.Int("prompt_tokens", quote.result.PromptTokens), zap.Int("completion_tokens", quote.result.CompletionTokens))
}

// settlementDetailLocked builds the consume-log projection of a settlement. Parameters:
// quote is the final price and end the end of the call; the caller holds e.mu. Returns: the
// projection.
func (e *realtimeCallEngine) settlementDetailLocked(quote realtimeCallQuote, end time.Time) model.ConsumeLogReconcileDetail {
	metadata := quote.metadata
	if metadata == nil {
		metadata = model.LogMetadata{}
	}
	metadata["live_session_id"], metadata["live_transport"] = e.id, e.record.Transport
	metadata["realtime_budget_reserved"], metadata["realtime_budget_top_ups"] = e.reserved, e.topUps
	if e.unfunded > 0 {
		metadata["realtime_budget_exhausted"], metadata["realtime_budget_unfunded_estimate"] = true, e.unfunded
	}
	if reason := e.StopReason(); reason != nil {
		metadata["live_stop_reason"] = reason.Code
	}
	if unobserved := e.ledger.Unobserved(); unobserved > 0 && e.pricing.GroupRatio != 0 {
		metadata["billing_estimate_reason"], metadata["realtime_unobserved_responses"] = realtime.ReasonUnobservedResponse, unobserved
	}
	if carried := e.ledger.Carried(); carried > 0 {
		metadata["live_unreadable_evidence_quota"], metadata[model.LogMetadataKeyEstimatedCharge] = carried, true
	}
	metadata[model.LogMetadataKeyUserAPIFormat] = relaymode.String(relaymode.Realtime)
	metadata[model.LogMetadataKeyUpstreamAPIFormat] = apitype.String(e.meta.APIType)
	content := "Realtime call over " + e.record.Transport
	return model.ConsumeLogReconcileDetail{FinalQuota: quote.total, Content: content, PromptTokens: quote.result.PromptTokens,
		CompletionTokens: quote.result.CompletionTokens, CachedPromptTokens: quote.result.CachedPromptTokens,
		ElapsedTime: max(end.Sub(e.started), 0).Milliseconds(), Metadata: metadata}
}
