package controller

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// GPT-Live funding parameters. Session time is billed per second from the
// provider's usage snapshots; the gateway funds ahead of wall-clock time so an
// unfunded session is stopped within one lookahead window.
const (
	// liveSessionLookahead is the session time funded beyond elapsed time.
	liveSessionLookahead = 60 * time.Second
	// liveSessionInitSeconds covers the documented 15-second initialization
	// duration a session may bill before it starts running.
	liveSessionInitSeconds = 15
	// liveBackendInputEstimate bounds the input tokens of one unreceipted
	// delegated Responses call (the Live context window is 128K tokens; the
	// backend receives a compacted history).
	liveBackendInputEstimate = 32 << 10
)

// gptLiveSpendGate is the controller-owned openai.LiveFunding of one GPT-Live
// session. It prices duration and backend receipts with the settlement
// resolver and extends the reservation with the same atomic user-and-token
// debit as admission. It never retains the gin context.
type gptLiveSpendGate struct {
	mu                 sync.Mutex
	ctx                context.Context
	lg                 glog.Logger
	tokenID            int
	userID             int
	pricing            quota.ComputeInput
	initial            int64
	reserved           int64
	committed          int64
	pending            int64
	pendingSettings    []realtime.OpenAILiveBackendSettings
	closed             bool
	finalDurationQuota int64
	started            time.Time
	backend            string
	maxOutput          int64
	topUps             int
	exhausted          bool
	unfunded           int64
	evidence           int64
	// video bills every active second with the video-input surcharge.
	video bool
	// reserve debits a reservation increment; it defaults to the plain
	// user-and-token debit and is replaced by a durable, row-tracked debit
	// for monitored WebRTC sessions.
	reserve func(ctx context.Context, chunk, delta int64) (int64, error)
}

// newGPTLiveSpendGate prices the admission reservation of a session.
// Parameters: c supplies the logger, m the payer, pricing the settlement
// inputs without usage. Returns: the gate with its initial reservation (not
// yet debited), or an error when session time has no price.
func newGPTLiveSpendGate(c *gin.Context, m *meta.Meta, pricing quota.ComputeInput) (*gptLiveSpendGate, error) {
	return newDetachedGPTLiveSpendGate(relayctx.Detach(c), gmw.GetLogger(c), m.TokenId, m.UserId, pricing, false)
}

// newDetachedGPTLiveSpendGate prices the admission reservation without a gin
// context. Parameters: ctx is a detached context for reservation writes, lg
// logs, tokenID/userID identify the payer, pricing holds the settlement
// inputs and video bills active seconds with the video surcharge. Returns:
// the gate with its initial reservation (not yet debited), or an error when
// session time (or video input) has no price.
func newDetachedGPTLiveSpendGate(ctx context.Context, lg glog.Logger, tokenID, userID int, pricing quota.ComputeInput,
	video bool) (*gptLiveSpendGate, error) {
	g := &gptLiveSpendGate{ctx: ctx, lg: lg, tokenID: tokenID, userID: userID, pricing: pricing, video: video}
	g.pricing.Usage = nil
	g.reserve = func(ctx context.Context, chunk, delta int64) (int64, error) {
		return extendRealtimeReservation(ctx, g.lg, g.tokenID, g.userID, chunk, delta)
	}
	initial, err := g.durationQuota(liveSessionLookahead.Seconds() + liveSessionInitSeconds)
	if err != nil {
		return nil, err
	}
	g.initial = initial
	return g, nil
}

// durationQuota prices active session seconds, with the video surcharge for
// a video session. Parameters: seconds is the duration. Returns: grouped
// quota, or an error when duration (or video input) is unpriced.
func (g *gptLiveSpendGate) durationQuota(seconds float64) (int64, error) {
	record := realtime.Record{Duration: true, Seconds: seconds}
	if g.video {
		record.VideoSeconds = seconds
	}
	cost, unpriced := priceRealtimeRecord(g.pricing, record, g.pricing.GroupRatio)
	if unpriced {
		return 0, errors.Wrap(realtime.ErrInvalidPrice, "GPT-Live session duration has no price")
	}
	return cost, nil
}

// backendEstimateLocked bounds one unreceipted delegated Responses call.
// Parameters: none; the caller holds g.mu. Returns: grouped quota, or an error
// when the admitted backend model cannot be priced.
func (g *gptLiveSpendGate) backendEstimateLocked() (int64, error) {
	total := int64(0)
	// Every outstanding response retains the configuration in effect when
	// it started. Legacy state without a detailed snapshot uses the saved
	// defaults, not a later client update.
	for i := int64(0); i < g.pending; i++ {
		settings := realtime.OpenAILiveBackendSettings{Model: g.backend, MaxOutput: g.maxOutput}
		if i < int64(len(g.pendingSettings)) {
			settings = g.pendingSettings[i]
		}
		if settings.Model == "" {
			continue
		}
		output := settings.MaxOutput
		if output <= 0 {
			output = int64(config.DefaultMaxToken)
		}
		tokens := realtime.Tokens{Input: liveBackendInputEstimate, Text: liveBackendInputEstimate, Output: output, OutputText: output}
		cost, unpriced := priceRealtimeRecord(g.pricing, realtime.Record{Model: settings.Model, Tokens: tokens}, g.pricing.GroupRatio)
		if unpriced {
			return 0, errors.Wrapf(realtime.ErrInvalidPrice, "delegated backend model %q has no price", settings.Model)
		}
		total += min(cost, math.MaxInt64/4-total)
	}
	return total, nil
}

// needLocked returns the reservation required at now. Parameters: now is the
// current time; the caller holds g.mu. Returns: quota or a pricing error.
func (g *gptLiveSpendGate) needLocked(now time.Time, lookahead time.Duration) (int64, error) {
	elapsed := 0.0
	if !g.started.IsZero() {
		elapsed = max(now.Sub(g.started).Seconds(), 0)
	}
	duration := g.finalDurationQuota
	if !g.closed {
		var err error
		duration, err = g.durationQuota(elapsed + lookahead.Seconds() + liveSessionInitSeconds)
		if err != nil {
			return 0, err
		}
	}
	backend, err := g.backendEstimateLocked()
	if err != nil {
		return 0, err
	}
	return min(duration+g.committed+backend, math.MaxInt64/2), nil
}

// ensureLocked keeps the reservation at or above need. Parameters: need is
// the required quota; the caller holds g.mu. Returns: nil, or an error
// wrapping realtime.ErrBudgetExhausted after which every call fails.
func (g *gptLiveSpendGate) ensureLocked(need int64) error {
	if g.exhausted {
		return errors.WithStack(realtime.ErrBudgetExhausted)
	}
	if need <= g.reserved {
		return nil
	}
	ctx, cancel := context.WithTimeout(g.ctx, liveSpendTopUpTimeout)
	defer cancel()
	amount, err := g.reserve(ctx, g.initial, need-g.reserved)
	if err != nil {
		g.exhausted, g.unfunded = true, need-g.reserved
		// Insufficient quota is a client condition: WARN without a stack.
		g.lg.Warn("GPT-Live session budget exhausted", zap.String("error", err.Error()), zap.Int64("reserved_quota", g.reserved),
			zap.Int64("required_quota", need))
		return errors.Wrap(realtime.ErrBudgetExhausted, "insufficient quota for GPT-Live session")
	}
	g.reserved += amount
	g.topUps++
	g.lg.Debug("GPT-Live session budget extended", zap.Int64("increment_quota", amount),
		zap.Int64("reserved_quota", g.reserved), zap.Int64("committed_quota", g.committed))
	return nil
}

// Start marks when provider session time may begin. Parameters: at is the
// upstream session start. Returns: nothing.
func (g *gptLiveSpendGate) Start(at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.started = at
}

// Tick extends the reservation ahead of elapsed time. Parameters: now is the
// tick time. Returns: an error when the session must stop.
func (g *gptLiveSpendGate) Tick(now time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	need, err := g.needLocked(now, liveSessionLookahead)
	if err != nil {
		g.exhausted = true
		g.lg.Warn("GPT-Live session funding cannot be priced", zap.Error(err))
		return errors.Wrap(realtime.ErrBudgetExhausted, "unpriceable GPT-Live funding")
	}
	return g.ensureLocked(need)
}

// Observe commits backend receipts and funds newly started backend work.
// Parameters: progress is the result of one upstream frame. Returns: an error
// when the session must stop.
func (g *gptLiveSpendGate) Observe(progress realtime.OpenAILiveProgress) error {
	if len(progress.NewRecords) == 0 && !progress.Delegated && progress.Pending == nil && progress.Backend == nil && !progress.Closed {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if progress.Backend != nil {
		if progress.Backend.Model != "" {
			g.backend = progress.Backend.Model
		}
		if progress.Backend.MaxOutput > 0 {
			g.maxOutput = progress.Backend.MaxOutput
		}
	}
	for _, record := range progress.NewRecords {
		cost, unpriced := priceRealtimeRecord(g.pricing, record, g.pricing.GroupRatio)
		if unpriced {
			g.lg.Warn("GPT-Live backend receipt is a pricing lower bound", zap.String("backend_model", record.Model))
		}
		g.committed += min(cost, math.MaxInt64/2-g.committed)
	}
	if progress.Pending != nil {
		g.setPendingLocked(progress.Pending)
	} else {
		// Compatibility for older callers without a keyed snapshot.
		for range progress.NewRecords {
			g.pending = max(g.pending-1, 0)
			if len(g.pendingSettings) > 0 {
				g.pendingSettings = g.pendingSettings[1:]
			}
		}
		if progress.Delegated {
			g.pending++
			g.pendingSettings = append(g.pendingSettings, realtime.OpenAILiveBackendSettings{Model: g.backend, MaxOutput: g.maxOutput})
		}
	}
	if progress.Closed {
		g.closed = true
		if progress.FinalDuration != nil {
			cost, unpriced := priceRealtimeRecord(g.pricing, *progress.FinalDuration, g.pricing.GroupRatio)
			if unpriced {
				g.finalDurationQuota = g.reserved
			} else {
				g.finalDurationQuota = cost
			}
		}
		// Final usage is authoritative. Do not initiate an extra duration
		// top-up while the transport drains after session.closed.
		if len(progress.NewRecords) == 0 && !progress.Delegated {
			return nil
		}
	}
	if !progress.Delegated && progress.Pending == nil && len(progress.NewRecords) == 0 {
		// Acknowledgement alone changes defaults, never funds old work.
		return nil
	}
	need, err := g.needLocked(time.Now(), liveSessionLookahead)
	if err != nil {
		g.exhausted = true
		g.lg.Warn("GPT-Live backend work cannot be priced", zap.Error(err))
		return errors.Wrap(realtime.ErrBudgetExhausted, "unpriceable GPT-Live backend work")
	}
	return g.ensureLocked(need)
}

// setPendingLocked records a complete backend snapshot from the collector.
// Fill missing metadata only when observing the response, not on later ticks.
func (g *gptLiveSpendGate) setPendingLocked(pending []realtime.OpenAILiveBackendSettings) {
	g.pending = int64(len(pending))
	g.pendingSettings = append(g.pendingSettings[:0], pending...)
	for i := range g.pendingSettings {
		settings := &g.pendingSettings[i]
		if settings.Model == "" {
			settings.Model = g.backend
		}
		if settings.MaxOutput <= 0 {
			settings.MaxOutput = g.maxOutput
		}
	}
}

// SetBackend records the admitted delegated model. Parameters: model is the
// backend model and maxOutputTokens its effective output limit. Returns: none.
func (g *gptLiveSpendGate) SetBackend(model string, maxOutputTokens int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.backend, g.maxOutput = model, maxOutputTokens
}

// Finish records the conservative evidence kept when final usage is missing:
// elapsed session time at the active rate, committed backend receipts and
// unreceipted backend calls. Parameters: end is when the session stopped.
// Returns: none; unpriceable evidence keeps the whole reservation.
func (g *gptLiveSpendGate) Finish(end time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	evidence, err := g.needLocked(end, 0)
	if err != nil {
		g.lg.Warn("GPT-Live unreceipted work is unpriceable; keeping the reservation", zap.Error(err))
		g.evidence = g.reserved
		return
	}
	g.evidence = evidence
}

// restore resumes an adopted session's funding state. Parameters: started is
// the provider session start, initial/reserved/committed the persisted
// quotas, backend and maxOutput the delegation, pending the unreceipted
// backend calls. Returns: none.
func (g *gptLiveSpendGate) restore(started time.Time, initial, reserved, committed int64, backend string, maxOutput int64, pending int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.started, g.initial, g.reserved, g.committed = started, initial, reserved, committed
	g.backend, g.maxOutput, g.pending = backend, maxOutput, int64(pending)
	g.pendingSettings = nil
	for i := 0; i < pending; i++ {
		g.pendingSettings = append(g.pendingSettings, realtime.OpenAILiveBackendSettings{Model: backend, MaxOutput: maxOutput})
	}
}

// restoreLedger seeds a new or adopted ledger from admitted settings and
// restores its per-response funding state and any confirmed final duration.
func (g *gptLiveSpendGate) restoreLedger(ledger *realtime.OpenAILiveLedger) {
	g.mu.Lock()
	defer g.mu.Unlock()
	settings := ledger.BackendSettings()
	if settings.Model != "" {
		g.backend = settings.Model
	}
	if settings.MaxOutput > 0 {
		g.maxOutput = settings.MaxOutput
	}
	ledger.SetBackend(g.backend, g.maxOutput)
	g.setPendingLocked(ledger.PendingBackendSettings())
	if final, ok := ledger.FinalDuration(); ok {
		g.closed = true
		cost, unpriced := priceRealtimeRecord(g.pricing, final, g.pricing.GroupRatio)
		if unpriced {
			g.finalDurationQuota = g.reserved
		} else {
			g.finalDurationQuota = cost
		}
	}
}

// snapshot returns the persisted funding counters. Parameters: none.
// Returns: reserved and committed quota.
func (g *gptLiveSpendGate) snapshot() (int64, int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reserved, g.committed
}

// goneSettlement returns the funding state of a session that ended while
// unobserved (the provider no longer knows it, or it was never confirmed).
// Its floor is NOT capped by the reservation: elapsed wall-clock time until
// end, at the active (and video) rate, plus committed and pending backend
// work is an upper bound of the provider charge, settled as an estimate that
// may exceed the prepaid amount. Parameters: end bounds the session. Returns:
// the funding state.
func (g *gptLiveSpendGate) goneSettlement(end time.Time) realtimeReservation {
	g.mu.Lock()
	evidence, err := g.needLocked(end, 0)
	g.mu.Unlock()
	state := g.settlement()
	if err != nil {
		g.lg.Warn("GPT-Live unobserved session is unpriceable; keeping the reservation", zap.String("error", err.Error()))
		return state
	}
	state.EstimateFloor = max(g.initial, evidence)
	state.Metadata["live_session_unobserved_end"] = true
	return state
}

// settlement returns the funding state for the final ledger. Parameters: none.
// Returns: the total reservation and the estimate floor for missing usage: at
// least the admission reservation and the priced evidence, never more than the
// prepaid reservation.
func (g *gptLiveSpendGate) settlement() realtimeReservation {
	g.mu.Lock()
	defer g.mu.Unlock()
	floor := min(max(g.initial, g.evidence), g.reserved)
	metadata := model.LogMetadata{"realtime_budget_reserved": g.reserved, "realtime_budget_top_ups": g.topUps,
		"live_transport": "websocket"}
	if g.exhausted {
		metadata["realtime_budget_exhausted"] = true
		if g.unfunded > 0 {
			metadata["realtime_budget_unfunded_estimate"] = g.unfunded
		}
	}
	return realtimeReservation{Reserved: g.reserved, EstimateFloor: floor, Metadata: metadata}
}
