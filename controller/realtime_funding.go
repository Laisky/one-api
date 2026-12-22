package controller

import (
	"context"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/model"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// extendRealtimeReservation atomically debits at least delta from the user and
// finite token of a running realtime session. It first tries one chunk-sized
// increment to limit database writes, then the exact shortfall. Parameters:
// ctx bounds the write, lg logs cache drift, tokenID/userID identify the
// payer, chunk is the preferred increment and delta the positive shortfall.
// Returns: the debited amount or the reservation error.
func extendRealtimeReservation(ctx context.Context, lg glog.Logger, tokenID, userID int, chunk, delta int64) (int64, error) {
	amount := max(delta, chunk)
	err := model.PreConsumeTokenQuota(ctx, tokenID, amount)
	if err != nil && amount > delta {
		amount = delta
		err = model.PreConsumeTokenQuota(ctx, tokenID, amount)
	}
	if err != nil {
		return 0, errors.Wrap(err, "extend realtime reservation")
	}
	if cacheErr := model.CacheDecreaseUserQuota(ctx, userID, amount); cacheErr != nil {
		lg.Warn("failed to sync user quota cache after realtime reservation", zap.Error(cacheErr))
	}
	return amount, nil
}

// priceRealtimeRecord prices one record with the settlement resolver.
// Parameters: pricing holds the session prices without usage, record is a
// validated receipt or estimate and group the group multiplier. Returns: the
// rounded quota and whether any bucket was unpriceable (a lower bound).
func priceRealtimeRecord(pricing quota.ComputeInput, record realtime.Record, group float64) (int64, bool) {
	return priceRealtimeRecords(pricing, []realtime.Record{record}, group)
}

// priceRealtimeRecords prices the records of one session together, rounded once like
// its settlement. Parameters: pricing holds the session prices without usage, records
// are receipts or estimates and group is the group multiplier. Returns: the quota and
// whether any usage has no price of its own.
func priceRealtimeRecords(pricing quota.ComputeInput, records []realtime.Record, group float64) (int64, bool) {
	ledger := realtime.NewLedger()
	ledger.Records = records
	for _, record := range records {
		ledger.InputTokens += record.Tokens.Input
		ledger.OutputTokens += record.Tokens.Output
	}
	input := pricing
	input.GroupRatio = group
	input.Usage = &relaymodel.Usage{Realtime: ledger}
	result := quota.Compute(input)
	return result.TotalQuota, result.UnpricedUsage || result.FallbackPriced
}
