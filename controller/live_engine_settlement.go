package controller

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// liveSettleAttempts bounds the in-process settlement writes. A session that
// cannot be settled stays open and is recovered when its lease expires.
const liveSettleAttempts = 5

// liveModelRepriced labels work of a model without a price, charged as the
// admitted backend model.
const liveModelRepriced = "reported_model_priced_as_admitted_backend"

// liveQuote is the complete price of a session up to one instant.
type liveQuote struct {
	result    quotautil.ComputeResult
	usage     *rmodel.Usage
	tools     *model.ToolUsageSummary
	estimated bool
}

// quoteLocked prices the session as if it ended at end. Confirmed usage is charged
// as reported and missing usage as a labelled estimate. Admission, funding and
// settlement all call it. Parameters: end is the assumed end, bounded by the
// provider expiry, and extra the additional session time a funding quote covers in
// advance, together with one delegated call; the caller holds e.mu. Returns: the
// quote.
func (e *liveEngine) quoteLocked(end time.Time, extra time.Duration) liveQuote {
	if expiry := e.expiryLocked(); end.After(expiry) {
		end = expiry
	}
	elapsed := max(end.Sub(e.started), 0) + extra + liveSessionInit
	ledger, estimated := e.ledger.Final(realtime.OpenAILiveEstimates{Seconds: elapsed.Seconds(), Call: e.estimateCall(e.largestCallLocked()),
		DecisionInput: max(liveDecisionTypicalInput, e.ledger.LargestDecision()), WarmUpInput: liveWarmUpTypicalInput})
	if extra > 0 {
		e.reserveNextCallLocked(ledger)
	}
	estimated = e.repriceLocked(ledger) || estimated
	quote := liveQuote{usage: &rmodel.Usage{Realtime: ledger}, estimated: estimated}
	unpricedTools := false
	for _, record := range ledger.Records {
		if len(record.Tools) == 0 {
			continue
		}
		charge, priced := e.tools(record.Model, record.Tools)
		unpricedTools = unpricedTools || !priced
		if quote.tools == nil {
			quote.tools = &model.ToolUsageSummary{Counts: map[string]int{}, CostByTool: map[string]int64{}}
		}
		for name, count := range record.Tools {
			quote.tools.Counts[name] += int(min(count, math.MaxInt32))
		}
		for name, cost := range charge {
			quote.tools.CostByTool[name] = saturatingAdd(quote.tools.CostByTool[name], cost)
			quote.tools.TotalCost = saturatingAdd(quote.tools.TotalCost, cost)
		}
	}
	quote.usage.ToolsCost = e.ledger.Carried()
	if quote.tools != nil {
		quote.usage.ToolsCost = saturatingAdd(quote.usage.ToolsCost, quote.tools.TotalCost)
	}
	input := e.pricing
	input.Usage = quote.usage
	quote.result = quotautil.Compute(input)
	quote.estimated = quote.estimated || e.ledger.Carried() > 0
	if unpricedTools {
		quote.result.UnpricedUsage = true
		quote.result.BillingIssues = append(quote.result.BillingIssues, "hosted tool work has no price")
	}
	if e.pricing.GroupRatio == 0 && !unpricedTools {
		// Unpriced tokens of a free group cost nothing.
		quote.result.UnpricedUsage = false
	}
	return quote
}

// reserveNextCallLocked adds the cost of the next delegated call to a funding quote.
// The provider starts such calls by itself, so a payer who cannot cover one is
// refused or stopped before it runs instead of being left in debt. A running call
// already holds that cost. Parameters: ledger is modified in place; the caller holds
// e.mu. Returns: none.
func (e *liveEngine) reserveNextCallLocked(ledger *realtime.Ledger) {
	next := e.ledger.Backend()
	if next.Model == "" || len(e.ledger.Pending()) > 0 {
		return
	}
	next.ID = "next"
	record := e.estimateCall(e.largestCallLocked())(next)
	record.Estimate = "next_backend_call"
	ledger.Records = append(ledger.Records, record)
}

// saturatingAdd adds two non-negative quota amounts without overflowing.
func saturatingAdd(a, b int64) int64 {
	if a > math.MaxInt64/4-min(b, math.MaxInt64/4) {
		return math.MaxInt64 / 4
	}
	return a + b
}

// largestCallLocked returns the largest backend input this session has reported,
// or the typical one. The caller holds e.mu.
func (e *liveEngine) largestCallLocked() int64 {
	largest := int64(liveBackendTypicalInput)
	confirmed, _ := e.ledger.Final(realtime.OpenAILiveEstimates{})
	for _, record := range confirmed.Records {
		if record.Model != "" {
			largest = max(largest, record.Tokens.Input)
		}
	}
	return largest
}

// estimateCall returns the substitute receipt of one backend call. A call the
// provider announced is charged at the most it can have used; an assumed one at the
// largest size this session has shown. Parameters: assumed is that size. Returns:
// the estimator.
func (e *liveEngine) estimateCall(assumed int64) func(realtime.OpenAILiveCall) realtime.Record {
	return func(call realtime.OpenAILiveCall) realtime.Record {
		input, output := assumed, call.MaxOutput
		if call.ID != "" {
			input = max(assumed, liveBackendContext)
		}
		if output <= 0 {
			output = int64(config.DefaultMaxToken)
		}
		// The whole input may have been written to the prompt cache, which costs
		// more than reading it once.
		return realtime.Record{Model: call.Model, ServiceTier: call.ServiceTier, Tokens: realtime.Tokens{Input: input, Text: input,
			CacheWrite: input, Output: output, OutputText: output}}
	}
}

// repriceLocked charges backend work whose reported model has no price, such as a
// dated snapshot, as the admitted backend model. Parameters: ledger is modified in
// place; the caller holds e.mu. Returns: whether a record changed.
func (e *liveEngine) repriceLocked(ledger *realtime.Ledger) bool {
	priced := func(name string) bool {
		cfg, known := pricing.ResolveModelConfigRatioOnly(name, e.pricing.ChannelModelConfigs, e.pricing.PricingAdaptor, e.pricing.RequestTime)
		return name != "" && known && cfg.Ratio > 0
	}
	fallback := e.ledger.Backend().Model
	if !priced(fallback) {
		fallback = e.record.BackendModel
	}
	changed := false
	for i := range ledger.Records {
		record := &ledger.Records[i]
		if record.Model == "" || priced(record.Model) || !priced(fallback) {
			continue
		}
		record.Model, changed = fallback, true
		if record.Estimate == "" {
			record.Estimate = liveModelRepriced
		}
	}
	return changed
}

// recoverReceipts asks the provider for backend calls whose terminal event was not
// observed. It takes no parameters; calls that stay unknown settle as estimates.
func (e *liveEngine) recoverReceipts() {
	target := openai.LiveTargetFromMeta(e.meta)
	if target.APIKey == "" {
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.ReceiptRecovery)
	defer cancel()
	unavailable := map[string]struct{}{}
	for {
		e.mu.Lock()
		pending := e.ledger.Pending()
		e.mu.Unlock()
		running := false
		for _, call := range pending {
			if _, known := unavailable[call.ID]; known || ctx.Err() != nil {
				continue
			}
			frame, err := openai.FetchLiveBackendReceipt(ctx, target, call.ID)
			if errors.Is(err, openai.ErrLiveReceiptPending) {
				running = true
				continue
			}
			if err != nil {
				unavailable[call.ID] = struct{}{}
				e.lg.Debug("GPT-Live backend receipt is not retrievable", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
				continue
			}
			e.mu.Lock()
			_, err = e.ledger.Observe(frame)
			e.mu.Unlock()
			if err != nil {
				unavailable[call.ID] = struct{}{}
				e.lg.Warn("GPT-Live recovered receipt needs reconciliation", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
			}
		}
		if !running {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// observedEnd returns the latest instant at which a WebSocket session can have been
// running: the moment its provider connection was found lost, or now while it is still
// attached. A connection given up for its silence, unlike one that was closed or reset,
// may still look intact to the provider, which gets one more lookahead to notice. It
// takes no parameters.
func (e *liveEngine) observedEnd() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.detachedAt.IsZero():
		return time.Now()
	case e.detachedAt.Sub(e.gapStart) >= e.timings.Link.Silence:
		return e.detachedAt.Add(e.timings.Lookahead)
	default:
		return e.detachedAt
	}
}

// settleUnjoined charges a session that may exist but whose answer never reached the
// caller. Nobody can have joined it or caused backend work, so it is charged one
// lookahead of session time. It takes no parameters and returns the outcome.
func (e *liveEngine) settleUnjoined() liveSettlement {
	e.mu.Lock()
	e.gapStart = time.Time{}
	e.mu.Unlock()
	return e.settle(e.started.Add(e.timings.Lookahead))
}

// liveSettlement reports a finished session. Durable is false when the row is still
// open, or owned by another instance, and will be settled by recovery. Refused means
// the provider refused the session before it started, so nothing was charged.
type liveSettlement struct {
	Quota                          int64
	PromptTokens, CompletionTokens int
	Durable, Refused               bool
}

// settle charges the finished session exactly once and closes its row. Parameters:
// end is the latest instant at which the session can have been running. Returns: the
// outcome.
func (e *liveEngine) settle(end time.Time) liveSettlement {
	e.mu.Lock()
	e.accountGapLocked(end)
	e.finishing = true
	e.mu.Unlock()
	if e.beatStop == nil {
		// Receipts and retried writes may outlast the lease.
		e.startHeartbeat()
	}
	e.recoverReceipts()
	e.haltHeartbeat()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.isLost() {
		return liveSettlement{}
	}
	quote := e.quoteLocked(end, 0)
	total, state := quote.result.TotalQuota, model.LiveSessionSettled
	switch {
	case e.ledger.Refused():
		total, state = 0, model.LiveSessionFailed
	case quote.result.UnpricedUsage:
		total = max(total, e.reserved)
	}
	refused := state == model.LiveSessionFailed
	return liveSettlement{Quota: total, PromptTokens: quote.result.PromptTokens, CompletionTokens: quote.result.CompletionTokens,
		Refused: refused, Durable: e.close(state, total, e.settlementDetail(quote, end, total, refused), quote)}
}

// close commits the terminal state and the money in one transaction, retrying
// transient failures. Parameters: state, total and detail are the settlement and
// quote its tool usage; the caller holds e.mu. Returns: whether it is durable.
func (e *liveEngine) close(state string, total int64, detail model.ConsumeLogReconcileDetail, quote liveQuote) bool {
	evidence, err := e.ledger.ExportState()
	if err != nil {
		e.lg.Error("GPT-Live final state cannot be exported", zap.String("live_session_id", e.id), zap.Error(err))
	}
	if !e.commitLocked(state, total, evidence, detail) {
		return false
	}
	if quote.tools != nil {
		ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
		defer cancel()
		model.RecordToolLogs(ctx, e.consumeLog(), quote.tools)
	}
	seconds, paused, _ := e.ledger.Snapshot()
	e.lg.Info("GPT-Live session settled", zap.String("live_session_id", e.id), zap.String("state", state),
		zap.Float64("reported_seconds", seconds), zap.Float64("reported_paused_seconds", paused),
		zap.Bool("final_usage_confirmed", e.ledger.Closed()), zap.Bool("estimated", quote.estimated),
		zap.Int64("quota", total), zap.Int64("reserved_quota", e.reserved))
	return true
}

// settlementDetail builds the consume-log projection of a settlement. Parameters:
// quote is the final price, end the assumed end, total the charge and refused
// whether the provider refused the session. Returns: the bounded projection.
func (e *liveEngine) settlementDetail(quote liveQuote, end time.Time, total int64, refused bool) model.ConsumeLogReconcileDetail {
	metadata := realtimeReceiptMetadata(quote.usage, quote.result)
	if metadata == nil {
		metadata = model.LogMetadata{}
	}
	if quote.result.UpperBoundReason != "" && e.pricing.GroupRatio != 0 {
		metadata = relaycontroller.UpperBoundMetadata(metadata, quote.result.UpperBoundReason)
	}
	if (quote.estimated || quote.result.UnpricedUsage) && !refused {
		metadata[model.LogMetadataKeyEstimatedCharge] = true
		metadata["realtime_billing_complete"] = false
		metadata["realtime_observed_quota"] = quote.result.TotalQuota
	}
	metadata["live_session_id"], metadata["live_transport"] = e.id, e.record.Transport
	metadata["realtime_budget_reserved"], metadata["realtime_budget_top_ups"] = e.reserved, e.topUps
	if e.unfunded > 0 {
		metadata["realtime_budget_exhausted"], metadata["realtime_budget_unfunded_estimate"] = true, e.unfunded
	}
	if reason := e.StopReason(); reason != nil {
		metadata["live_stop_reason"] = reason.Code
	}
	if carried := e.ledger.Carried(); carried > 0 {
		metadata["live_unreadable_evidence_quota"] = carried
	}
	metadata[model.LogMetadataKeyUserAPIFormat] = relaymode.String(relaymode.Live)
	metadata[model.LogMetadataKeyUpstreamAPIFormat] = apitype.String(e.meta.APIType)
	var active, paused, video float64
	calls := 0
	for _, record := range quote.usage.Realtime.Records {
		switch {
		case record.Duration:
			active, paused, video = active+record.Seconds, paused+record.PausedSeconds, video+record.VideoSeconds
		case record.Estimate != realtime.LiveWarmUpEstimate:
			calls++
		}
	}
	content := fmt.Sprintf("GPT-Live session: active %.1fs, paused %.1fs, video %.1fs, backend receipts %d, tools cost %d, group rate %.2f",
		active, paused, video, calls, quote.usage.ToolsCost, e.pricing.GroupRatio)
	if refused {
		content = "refunded: live_session_refused_by_provider"
	}
	return model.ConsumeLogReconcileDetail{FinalQuota: total, Content: content, PromptTokens: quote.result.PromptTokens,
		CompletionTokens: quote.result.CompletionTokens, CachedPromptTokens: quote.result.CachedPromptTokens,
		ElapsedTime: max(end.Sub(e.started), 0).Milliseconds(), Metadata: metadata}
}
