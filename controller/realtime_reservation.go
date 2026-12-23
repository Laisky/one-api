package controller

import (
	"context"
	"math"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// liveSpendTopUpTimeout bounds one durable reservation increment, so a stalled
// database can neither hang a socket reader nor extend a session indefinitely.
const liveSpendTopUpTimeout = 10 * time.Second

// liveQuotaLimit bounds a single price so that sums of prices cannot overflow.
const liveQuotaLimit = math.MaxInt64 / 4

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

// sessionReservation is the reservation of a WebSocket session, which grows with its work.
// It is debited from user and token like the admission hold, so a crash or a missing
// receipt keeps what was funded. It never retains the gin context, and the mutex of its
// owner guards it.
type sessionReservation struct {
	ctx             context.Context
	lg              glog.Logger
	tokenID, userID int
	// pricing holds the settlement prices without usage.
	pricing quota.ComputeInput
	// initial is the admission hold and the preferred size of every extension.
	initial, reserved int64
	topUps            int
	// unfunded is the shortfall that the payer could not cover.
	unfunded int64
}

// newSessionReservation describes the reservation of an admitted session. Parameters: c
// supplies the logger, m the billed user and token, pricing the settlement prices and
// initial the admission hold, which the caller debits. Returns: the reservation.
func newSessionReservation(c *gin.Context, m *meta.Meta, pricing quota.ComputeInput, initial int64) sessionReservation {
	pricing.Usage = nil
	return sessionReservation{ctx: relayctx.Detach(c), lg: gmw.GetLogger(c), tokenID: m.TokenId, userID: m.UserId,
		pricing: pricing, initial: initial, reserved: initial}
}

// extend atomically debits at least shortfall from the user and finite token. It first tries
// one increment of the initial size to limit database writes, then the exact shortfall.
// Parameters: shortfall is the positive amount that the reservation lacks. Returns: the
// reservation error, after which the shortfall counts as unfunded.
func (r *sessionReservation) extend(shortfall int64) error {
	ctx, cancel := context.WithTimeout(r.ctx, liveSpendTopUpTimeout)
	defer cancel()
	amount := max(shortfall, r.initial)
	err := model.PreConsumeTokenQuota(ctx, r.tokenID, amount)
	if err != nil && amount > shortfall {
		amount = shortfall
		err = model.PreConsumeTokenQuota(ctx, r.tokenID, amount)
	}
	if err != nil {
		r.unfunded = shortfall
		return errors.Wrap(err, "extend realtime reservation")
	}
	if cacheErr := model.CacheDecreaseUserQuota(ctx, r.userID, amount); cacheErr != nil {
		r.lg.Warn("failed to sync user quota cache after realtime reservation", zap.Error(cacheErr))
	}
	r.reserved += amount
	r.topUps++
	return nil
}

// metadata describes the reservation for the consume log. Parameters: exhausted reports that
// the session was stopped because it could not be funded.
func (r *sessionReservation) metadata(exhausted bool) model.LogMetadata {
	metadata := model.LogMetadata{"realtime_budget_reserved": r.reserved, "realtime_budget_top_ups": r.topUps}
	if exhausted {
		metadata["realtime_budget_exhausted"] = true
	}
	if r.unfunded > 0 {
		metadata["realtime_budget_unfunded_estimate"] = r.unfunded
	}
	return metadata
}

// priceRealtimeRecords prices records of one session together, rounded once like its
// settlement. Parameters: pricing holds the session prices without usage, group is the
// group multiplier and records are receipts or estimates. Returns: the quota and whether
// any usage has no price of its own.
func priceRealtimeRecords(pricing quota.ComputeInput, group float64, records ...realtime.Record) (int64, bool) {
	ledger := realtime.NewLedger()
	ledger.Records = records
	for _, record := range records {
		ledger.InputTokens += record.Tokens.Input
		ledger.OutputTokens += record.Tokens.Output
	}
	pricing.GroupRatio, pricing.Usage = group, &relaymodel.Usage{Realtime: ledger}
	result := quota.Compute(pricing)
	return result.TotalQuota, result.UnpricedUsage || result.FallbackPriced
}
