package tooling

import (
	"context"
	"maps"
	"slices"

	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// maxLoggedToolCalls limits the count of a tool in the usage log, which gets one row
// for each call. The charge always covers all calls.
const maxLoggedToolCalls = 1000

// reconcileHostedReceipt combines the observed Responses receipt with the search
// counters of the response handlers. The provider's own search count wins;
// otherwise the larger count does, because a handler may know searches the output
// does not list. Parameters: c and meta are the request's, and counts holds the
// handlers' counters, from which the searches covered by the receipt are removed.
// Returns: the receipt, empty when nothing was observed.
func reconcileHostedReceipt(c *gin.Context, meta *metalib.Meta, counts map[string]int) HostedToolReceipt {
	receipt, observed, overflow := hostedToolReceipt(c, meta)
	if overflow {
		lg := gmw.GetLogger(c)
		lg.Warn("an upstream event was too large to inspect for hosted tool charges")
	}
	if !observed {
		return receipt
	}
	counted := int64(max(counts[BuiltinWebSearch], 0))
	delete(counts, BuiltinWebSearch)
	seen := receipt.Calls[BuiltinWebSearch] + receipt.Calls[BuiltinWebSearchPreview]
	if !receipt.SearchesReported && counted > seen {
		name := BuiltinWebSearch
		if receipt.Calls[BuiltinWebSearchPreview] > 0 {
			name = BuiltinWebSearchPreview
		}
		receipt.addCall(name, counted-seen)
	}
	return receipt
}

// chargeHostedReceipt prices a hosted tool receipt for a request that is billed
// outside the group ratio, like every tool charge in ToolsCost, and records it in
// the tool usage summary. Parameters: ctx carries the request logger, source and
// modelName select the prices, receipt is the work, and summary receives counts,
// costs and the origin of each charge. Returns: the quota of the priced tools; an
// executed tool without a price is logged, because the provider has charged for it.
func chargeHostedReceipt(ctx context.Context, source HostedToolPolicy, modelName string, receipt HostedToolReceipt, summary *model.ToolUsageSummary) int64 {
	policy := source.resolve(ctx, modelName)
	cost, detail, err := policy.priceReceipt(ctx, source, modelName, receipt, 1)
	lg := gmw.GetLogger(ctx)
	if err != nil {
		lg.Error("executed hosted tools have no price and were not charged", zap.Error(err), zap.String("model", modelName))
	}
	units := policy.receiptUnits(receipt)
	if policy.imageTokens && detail[BuiltinImageGeneration] > 0 {
		for _, use := range receipt.Images {
			units[BuiltinImageGeneration] = saturatingAdd(units[BuiltinImageGeneration], max(use.Images, 1))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(units)) {
		count := int(min(units[name], maxLoggedToolCalls))
		if name == groqCodeSecond && count > 0 {
			count = 1 // the unit is a second of one run
		}
		summary.Counts[name] += count
		if detail[name] > 0 {
			summary.CostByTool[name] = saturatingAdd(summary.CostByTool[name], detail[name])
		}
		summary.Entries = append(summary.Entries, model.ToolUsageEntry{
			Tool: name, Source: estimateSource(receipt.Estimates[name]), Count: count, Cost: detail[name],
		})
		lg.Debug("applied hosted tool cost", zap.String("tool", name), zap.Int("count", count),
			zap.Int64("quota_cost", detail[name]), zap.String("source", estimateSource(receipt.Estimates[name])))
	}
	return cost
}

// ApplyHostedToolReceipt adds the charge of a receipt collected outside an HTTP
// response, such as from WebSocket frames, to the usage being settled. Parameters:
// ctx carries the request logger, source and modelName select the prices, receipt
// is the work, and usage receives the charge in ToolsCost. Returns: the summary for
// the consume log, nil when the receipt is empty.
func ApplyHostedToolReceipt(ctx context.Context, source HostedToolPolicy, modelName string, receipt HostedToolReceipt, usage *relaymodel.Usage) *model.ToolUsageSummary {
	if receipt.Empty() || usage == nil {
		return nil
	}
	summary := &model.ToolUsageSummary{Counts: make(map[string]int), CostByTool: make(map[string]int64)}
	summary.TotalCost = chargeHostedReceipt(ctx, source, modelName, receipt, summary)
	usage.ToolsCost = saturatingAdd(usage.ToolsCost, summary.TotalCost)
	return summary
}
