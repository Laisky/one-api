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
	mu        sync.Mutex
	ctx       context.Context
	lg        glog.Logger
	tokenID   int
	userID    int
	pricing   quota.ComputeInput
	initial   int64
	reserved  int64
	committed int64
	pending   int64
	started   time.Time
	backend   string
	maxOutput int64
	topUps    int
	exhausted bool
	unfunded  int64
	evidence  int64
}

// newGPTLiveSpendGate prices the admission reservation of a session.
// Parameters: c supplies the logger, m the payer, pricing the settlement
// inputs without usage. Returns: the gate with its initial reservation (not
// yet debited), or an error when session time has no price.
func newGPTLiveSpendGate(c *gin.Context, m *meta.Meta, pricing quota.ComputeInput) (*gptLiveSpendGate, error) {
	g := &gptLiveSpendGate{ctx: relayctx.Detach(c), lg: gmw.GetLogger(c), tokenID: m.TokenId, userID: m.UserId, pricing: pricing}
	g.pricing.Usage = nil
	initial, err := g.durationQuota(liveSessionLookahead.Seconds() + liveSessionInitSeconds)
	if err != nil {
		return nil, err
	}
	g.initial = initial
	return g, nil
}

// durationQuota prices active session seconds. Parameters: seconds is the
// duration. Returns: grouped quota, or an error when duration is unpriced.
func (g *gptLiveSpendGate) durationQuota(seconds float64) (int64, error) {
	cost, unpriced := priceRealtimeRecord(g.pricing, realtime.Record{Duration: true, Seconds: seconds}, g.pricing.GroupRatio)
	if unpriced {
		return 0, errors.Wrap(realtime.ErrInvalidPrice, "GPT-Live session duration has no price")
	}
	return cost, nil
}

// backendEstimateLocked bounds one unreceipted delegated Responses call.
// Parameters: none; the caller holds g.mu. Returns: grouped quota, or an error
// when the admitted backend model cannot be priced.
func (g *gptLiveSpendGate) backendEstimateLocked() (int64, error) {
	if g.backend == "" || g.pending == 0 {
		return 0, nil
	}
	output := g.maxOutput
	if output <= 0 {
		output = int64(config.DefaultMaxToken)
	}
	tokens := realtime.Tokens{Input: liveBackendInputEstimate, Text: liveBackendInputEstimate, Output: output, OutputText: output}
	cost, unpriced := priceRealtimeRecord(g.pricing, realtime.Record{Model: g.backend, Tokens: tokens}, g.pricing.GroupRatio)
	if unpriced {
		return 0, errors.Wrapf(realtime.ErrInvalidPrice, "delegated backend model %q has no price", g.backend)
	}
	return min(cost*g.pending, math.MaxInt64/4), nil
}

// needLocked returns the reservation required at now. Parameters: now is the
// current time; the caller holds g.mu. Returns: quota or a pricing error.
func (g *gptLiveSpendGate) needLocked(now time.Time, lookahead time.Duration) (int64, error) {
	elapsed := 0.0
	if !g.started.IsZero() {
		elapsed = max(now.Sub(g.started).Seconds(), 0)
	}
	duration, err := g.durationQuota(elapsed + lookahead.Seconds() + liveSessionInitSeconds)
	if err != nil {
		return 0, err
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
	amount, err := extendRealtimeReservation(ctx, g.lg, g.tokenID, g.userID, g.initial, need-g.reserved)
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
	if len(progress.NewRecords) == 0 && !progress.Delegated {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, record := range progress.NewRecords {
		cost, unpriced := priceRealtimeRecord(g.pricing, record, g.pricing.GroupRatio)
		if unpriced {
			g.lg.Warn("GPT-Live backend receipt is a pricing lower bound", zap.String("backend_model", record.Model))
		}
		g.committed = min(g.committed+cost, math.MaxInt64/2)
		g.pending = max(g.pending-1, 0)
	}
	if progress.Delegated {
		g.pending++
	}
	need, err := g.needLocked(time.Now(), liveSessionLookahead)
	if err != nil {
		g.exhausted = true
		g.lg.Warn("GPT-Live backend work cannot be priced", zap.Error(err))
		return errors.Wrap(realtime.ErrBudgetExhausted, "unpriceable GPT-Live backend work")
	}
	return g.ensureLocked(need)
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
