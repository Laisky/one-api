package tooling

import (
	"context"
	"maps"
	"slices"

	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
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
	units, detail, cost, err := policy.priceReceipt(ctx, source, modelName, receipt)
	lg := gmw.GetLogger(ctx)
	if err != nil {
		lg.Error("executed hosted tools have no price and were not charged", zap.Error(err), zap.String("model", modelName))
	}
	for _, name := range slices.Sorted(maps.Keys(units)) {
		count := units[name]
		if name == groqCodeSecond {
			count = min(count, 1) // the unit is a second of one run
		}
		entry := addUsageEntry(summary, name, estimateSource(policy.estimateOf(receipt, name)), count, detail[name])
		if entry.Cost > 0 {
			addUnits(&summary.CostByTool, name, entry.Cost)
		}
		lg.Debug("applied hosted tool cost", zap.String("tool", name), zap.Int("count", entry.Count),
			zap.Int64("quota_cost", entry.Cost), zap.String("source", entry.Source))
	}
	return cost
}

// addUsageEntry records the calls behind one charge in a tool usage summary. Parameters:
// tool, source, count and cost are the values of the entry. Returns: the entry.
func addUsageEntry(summary *model.ToolUsageSummary, tool, source string, count, cost int64) model.ToolUsageEntry {
	entry := model.ToolUsageEntry{Tool: tool, Source: source, Count: int(min(count, maxLoggedToolCalls)), Cost: cost}
	summary.Counts[tool] += entry.Count
	summary.Entries = append(summary.Entries, entry)
	return entry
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
	usage.ToolsCost = helper.SaturatingAdd(usage.ToolsCost, summary.TotalCost)
	return summary
}
