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

	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/tooling"
)

// liveSpendTopUpTimeout bounds one durable reservation increment, so a stalled
// database can neither hang a socket reader nor extend a session indefinitely.
const liveSpendTopUpTimeout = 10 * time.Second

// realtimeReservation is the durable funding state handed to settlement.
// Reserved is the quota debited before and during the session; EstimateFloor
// is the charge kept when receipts are missing; Metadata is bounded audit data.
type realtimeReservation struct {
	Reserved      int64
	EstimateFloor int64
	Metadata      model.LogMetadata
	// Tools lists the charged tools that the provider ran, for the tool log.
	Tools *model.ToolUsageSummary
}

// liveSpendGate is the controller-owned realtime.SpendGate of one Gemini Live
// session. It prices estimates and receipts with the same quota.Compute path as
// settlement, and extends the reservation with the same atomic user-and-token
// debit as admission. It never retains the gin context.
type liveSpendGate struct {
	mu        sync.Mutex
	ctx       context.Context
	lg        glog.Logger
	tokenID   int
	userID    int
	pricing   quota.ComputeInput
	funding   quota.LiveFunding
	chunk     int64
	initial   int64
	reserved  int64
	committed int64
	evidence  int64
	unfunded  int64
	topUps    int
	exhausted bool
	// unpriceable records that work was refused because its modality has no
	// price; the settlement metadata reports it.
	unpriceable bool
	// trailing records that only microphone audio was open at the end, whose bound then
	// replaces the initial reservation.
	trailing bool
	// tools admits and prices the tools that Google runs itself, per grounded prompt
	// or per query. The rest describes those of the finished session.
	tools              *tooling.GroundingTools
	toolUse            *model.ToolUsageSummary
	toolCounts         map[string]int64
	perPrompt, uncited bool
}

// newLiveSpendGate prepares the budget for an admitted session. Parameters: c
// supplies the request logger and identity, m the billed user and token,
// pricing the settlement inputs without usage, and reserved the admission
// reservation already debited. Returns: the gate, or an error wrapping
// realtime.ErrInvalidPrice when text, which every session produces, cannot be
// priced. A modality without a price does not refuse the session: its work is
// refused before forwarding, and it never sets the context or output rate.
func newLiveSpendGate(c *gin.Context, m *meta.Meta, pricing quota.ComputeInput, reserved int64) (*liveSpendGate, error) {
	g := &liveSpendGate{ctx: relayctx.Detach(c), lg: gmw.GetLogger(c), tokenID: m.TokenId, userID: m.UserId,
		pricing: pricing, chunk: reserved, initial: reserved, reserved: reserved}
	g.pricing.Usage = nil
	funding, err := quota.NewLiveFunding(pricing.ModelName, pricing.ChannelModelConfigs, pricing.PricingAdaptor, pricing.RequestTime)
	if err != nil {
		return nil, errors.Wrap(err, "prepare Gemini Live budget")
	}
	g.funding = funding
	g.tools, g.perPrompt = newLiveGrounding(g.ctx, c, m, pricing), geminiOpenaiCompatible.GeminiGroundsPerPrompt(pricing.ModelName)
	return g, nil
}

// Priceable reports whether every modality bucket of e has a price, without
// funding it. Parameters: e names modalities about to be enabled. Returns: nil,
// or an error wrapping realtime.ErrUnpriceableInput (or ErrQuotaOverflow).
func (g *liveSpendGate) Priceable(e realtime.Estimate) error {
	if _, err := g.priceEstimate(e); err != nil {
		g.mu.Lock()
		g.unpriceable = true
		g.mu.Unlock()
		return errors.Wrap(err, "check Gemini Live modality price")
	}
	return nil
}

// priceRecord prices one record with the settlement resolver. Parameters:
// record is validated token usage and group the group multiplier. Returns: the
// rounded quota and whether any bucket was unpriceable (a lower bound).
func (g *liveSpendGate) priceRecord(record realtime.Record, group float64) (int64, bool) {
	return priceRealtimeRecord(g.pricing, record, group)
}

// priceEstimate bounds unreceipted work with the admitted tariff. Parameters:
// e is the pending or observed token estimate. Returns: quota, or a pricing
// error that prevents forwarding the unpriced work.
func (g *liveSpendGate) priceEstimate(e realtime.Estimate) (int64, error) {
	cost, err := g.funding.Estimate(e, g.pricing.BilledGroupRatio())
	if err != nil {
		return 0, errors.Wrap(err, "price Gemini Live work")
	}
	tools, err := g.priceTools(e.Tools)
	if err != nil {
		return 0, err
	}
	return min(cost, liveQuotaLimit) + tools, nil
}

// Commit adds one authoritative receipt to observed spend. Parameters: record
// is a committed provider receipt. Returns: none. Per-receipt rounding can only
// overstate the session total that settlement rounds once.
func (g *liveSpendGate) Commit(record realtime.Record) {
	cost, unpriced := g.priceRecord(record, g.pricing.GroupRatio)
	tools, err := g.priceTools(realtime.HostedUsesOf(record.Tools))
	if err != nil {
		g.lg.Error("Gemini Live tools ran without a price", zap.Error(err))
	}
	cost = min(cost, liveQuotaLimit) + tools
	g.mu.Lock()
	defer g.mu.Unlock()
	if unpriced {
		g.lg.Debug("Gemini Live receipt is a pricing lower bound", zap.Int64("receipt_quota", cost))
	}
	g.committed = min(g.committed+cost, math.MaxInt64/2)
}

// Ensure keeps the durable reservation at or above observed spend plus
// pending. Parameters: pending bounds all unreceipted work. Returns: nil when
// funded, or an error wrapping realtime.ErrBudgetExhausted after which every
// later call also fails, so a refused session can never resume.
func (g *liveSpendGate) Ensure(pending realtime.Estimate) error {
	cost, priceErr := g.priceEstimate(pending)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.exhausted {
		return errors.WithStack(realtime.ErrBudgetExhausted)
	}
	if priceErr != nil {
		g.exhausted = true
		if errors.Is(priceErr, realtime.ErrUnpriceableInput) {
			// Work without a price is refused, never funded at zero; the
			// session stops and receipts of forwarded work still settle. The
			// transport reports the refusal; the settlement log records it.
			g.unpriceable = true
			return errors.Wrap(priceErr, "refuse unpriceable Live work")
		}
		g.lg.Warn("Gemini Live session budget exhausted", zap.Error(priceErr), zap.Int64("reserved_quota", g.reserved))
		return errors.Wrap(realtime.ErrBudgetExhausted, "unpriceable Live work")
	}
	need := min(g.committed+cost, math.MaxInt64/2)
	if need <= g.reserved {
		return nil
	}
	if err := g.topUpLocked(need - g.reserved); err != nil {
		g.exhausted, g.unfunded = true, need-g.reserved
		g.lg.Warn("Gemini Live session budget exhausted", zap.Error(err), zap.Int64("reserved_quota", g.reserved),
			zap.Int64("committed_quota", g.committed), zap.Int64("required_quota", need))
		return errors.Wrap(realtime.ErrBudgetExhausted, "insufficient quota for Live work")
	}
	return nil
}

// topUpLocked atomically debits at least delta from the user and finite token.
// It first tries one admission-sized chunk to limit database writes, then the
// exact shortfall. Parameters: delta is the positive shortfall. Returns: the
// final reservation error; the caller holds g.mu.
func (g *liveSpendGate) topUpLocked(delta int64) error {
	ctx, cancel := context.WithTimeout(g.ctx, liveSpendTopUpTimeout)
	defer cancel()
	amount, err := extendRealtimeReservation(ctx, g.lg, g.tokenID, g.userID, g.chunk, delta)
	if err != nil {
		return errors.Wrap(err, "extend Gemini Live reservation")
	}
	g.reserved += amount
	g.topUps++
	g.lg.Debug("Gemini Live session budget extended", zap.Int64("increment_quota", amount),
		zap.Int64("reserved_quota", g.reserved), zap.Int64("committed_quota", g.committed))
	return nil
}

// Finish records demonstrably received unreceipted work. Parameters: evidence
// excludes allowances of turns that never started. Returns: none; unpriceable
// evidence conservatively keeps the whole reservation.
func (g *liveSpendGate) Finish(evidence realtime.Estimate) {
	cost, err := g.priceEstimate(evidence)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.lg.Warn("Gemini Live unreceipted work is unpriceable; keeping the reservation", zap.Error(err))
		g.evidence = g.reserved
		return
	}
	g.evidence = cost
}

// FinishTrailingAudio implements realtime.TrailingAudioGate. Parameters: evidence is the
// audio that no turn answered and the bound of one turn that could have begun to. Returns:
// none; a bound that cannot be priced keeps the whole reservation like any other evidence.
func (g *liveSpendGate) FinishTrailingAudio(evidence realtime.Estimate) {
	g.mu.Lock()
	g.trailing = true
	g.mu.Unlock()
	g.Finish(evidence)
}

// settlement returns the funding state for the final ledger. Parameters: none.
// Returns: the total reservation and the estimate floor for missing receipts:
// at least the admission reservation and the priced evidence, but never more
// than the prepaid reservation, so estimates never create debt. When only
// microphone audio was open, the evidence bounds it and the admission
// reservation is no longer a floor.
func (g *liveSpendGate) settlement() realtimeReservation {
	g.mu.Lock()
	defer g.mu.Unlock()
	known := min(g.committed+g.evidence, math.MaxInt64/2)
	floor := min(max(g.initial, known), g.reserved)
	metadata := model.LogMetadata{"realtime_budget_reserved": g.reserved, "realtime_budget_top_ups": g.topUps}
	if g.trailing {
		floor = min(known, g.reserved)
		if g.evidence > 0 {
			metadata["billing_estimated"], metadata["billing_estimate_reason"] = true, realtime.ReasonTrailingAudio
		}
	}
	if g.exhausted {
		metadata["realtime_budget_exhausted"] = true
		if g.unfunded > 0 {
			metadata["realtime_budget_unfunded_estimate"] = g.unfunded
		}
	}
	if g.unpriceable {
		metadata["realtime_budget_refused_unpriced_modality"] = true
	}
	g.toolMetadataLocked(metadata)
	return realtimeReservation{Reserved: g.reserved, EstimateFloor: floor, Metadata: metadata, Tools: g.toolUse}
}
