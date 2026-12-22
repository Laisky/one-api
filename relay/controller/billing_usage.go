package controller

import (
	"cmp"
	"context"
	"maps"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

const responseSettlementKey = "billing_response_settlement_started"

// servedModelMetadataKey names the log entry of the model whose price was charged when
// the provider answered with another model than the requested one.
const servedModelMetadataKey = "served_model"

// BillingAllowsRetry reports whether another upstream attempt can be made
// without replaying committed output, a response submitted for settlement or an
// uncertain paid Jina call. It does not certify that settlement has committed. A
// caller whose Responses WebSocket is connected but not served has received nothing.
func BillingAllowsRetry(c *gin.Context) bool {
	return c != nil && (c.Writer == nil || !c.Writer.Written() || openai.HeldResponseWSClient(c) != nil) &&
		!c.GetBool(responseSettlementKey) && !JinaAttemptMayHaveCost(c)
}

// markResponseSettlement records an errored response with usage before
// asynchronous settlement. The outer retry loop must not replay it, except after an
// unusable answer that was charged by its own receipt (answerReceipt.recover): the
// client got nothing from it, and the retry has its own reservation.
func markResponseSettlement(c *gin.Context, usage *relaymodel.Usage, apiErr *relaymodel.ErrorWithStatusCode) {
	if apiErr != nil && usage != nil && attemptSettlementOf(c) == nil {
		c.Set(responseSettlementKey, true)
	}
}

// hasBillableUsage reports whether usage contains any measurable charge bucket,
// including cache-only and tool-only requests with zero ordinary token counts.
func hasBillableUsage(usage *relaymodel.Usage) bool {
	if usage == nil {
		return false
	}
	if usage.PromptTokens > 0 || usage.CompletionTokens > 0 || usage.ToolsCost > 0 ||
		usage.CacheWrite5mTokens > 0 || usage.CacheWrite1hTokens > 0 || usage.CacheWrite12hTokens > 0 || usage.CacheWriteTokens > 0 || usage.PromptAudioSeconds > 0 || usage.Realtime != nil {
		return true
	}
	if d := usage.PromptTokensDetails; d != nil {
		if d.CachedTokens > 0 || d.AudioTokens > 0 || d.TextTokens > 0 || d.ImageTokens > 0 ||
			d.VideoTokens > 0 || d.DocumentTokens > 0 || d.ImageCount > 0 || d.AudioSeconds > 0 || d.VideoFrames > 0 || d.DocumentPages > 0 {
			return true
		}
	}
	if d := usage.CompletionTokensDetails; d != nil {
		return d.AudioTokens > 0 || d.TextTokens > 0 || d.ReasoningTokens > 0
	}
	return false
}

// unpricedUsageEstimateReason marks a settlement that retained its reservation
// because the tariff could not authoritatively price the receipt.
const unpricedUsageEstimateReason = "unpriced_usage_retained_reservation"

// retainUnpricedUsage flags a receipt the tariff could not fully price so the
// caller's estimate floor keeps at least the reservation instead of trusting a
// partial or zero total. Parameters: ctx carries the request logger, usage is the
// settled receipt and result is its computed price. Returns: true when flagged.
func retainUnpricedUsage(ctx context.Context, usage *relaymodel.Usage, result quotautil.ComputeResult) bool {
	if usage == nil || !result.UnpricedUsage {
		return false
	}
	if usage.BillingEstimateReason == "" {
		usage.BillingEstimateReason = unpricedUsageEstimateReason
	}
	gmw.GetLogger(ctx).Warn("settlement could not price the receipt; retaining the reservation",
		zap.Int64("priced_quota", result.TotalQuota),
		zap.Strings("billing_issues", result.BillingIssues))
	return true
}

// cloneLogMetadata returns a writable copy of metadata so a caller can add
// keys without mutating the map it was given. Parameter metadata may be nil.
// It returns a non-nil map holding the same entries.
func cloneLogMetadata(metadata model.LogMetadata) model.LogMetadata {
	out := maps.Clone(metadata)
	if out == nil {
		out = make(model.LogMetadata)
	}
	return out
}

// billingEstimateMetadata adds an explicit estimation label without mutating an
// existing metadata map. An empty reason preserves measured-usage metadata.
func billingEstimateMetadata(metadata model.LogMetadata, reason string) model.LogMetadata {
	if reason == "" {
		return metadata
	}
	out := cloneLogMetadata(metadata)
	out["billing_estimated"] = true
	out[model.LogMetadataKeyEstimatedCharge] = true
	out["billing_estimate_reason"] = reason
	return out
}

// recordZeroCostAfterFailure avoids publishing a zero bill for retained Jina
// work or a failed refund. Other providers retain their existing error semantics.
func recordZeroCostAfterFailure(c *gin.Context, userID int, requestID string) error {
	if JinaAttemptMayHaveCost(c) || c.GetBool(responseSettlementKey) {
		return nil
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, 0); err != nil {
		return errors.Wrap(err, "record zero cost after confirmed failure")
	}
	return nil
}

// reportedCostFloorMetadata records that settlement charged the provider's
// reported cost because it exceeded the catalog price (OpenRouter's
// usage.cost), so an auditor can tell the charge from a catalog price. It also
// records the processing tier, multiplier and 12-hour cache writes that priced
// the request and the served model whose price was charged instead of the requested
// model's, and labels a price the receipt does not confirm. Parameters: metadata
// is the consume-log metadata (not mutated), usage the settled receipt and result its
// computed price. It returns metadata unchanged for a standard request charged at the
// catalog price. usage.BillingUpperBoundReason labels generated media that was charged
// at its dearest price.
func reportedCostFloorMetadata(metadata model.LogMetadata, usage *relaymodel.Usage, result quotautil.ComputeResult) model.LogMetadata {
	if usage == nil {
		return metadata
	}
	metadata = model.AppendProcessingMetadata(metadata, model.ProcessingLogDetail{
		ServiceTier: result.ServiceTier, Multiplier: result.ProcessingMultiplier, CacheWrite12hTokens: usage.CacheWrite12hTokens,
	})
	if result.ServedModel != "" {
		metadata = cloneLogMetadata(metadata)
		metadata[servedModelMetadataKey] = result.ServedModel
	}
	if !result.ReportedCostFloor {
		return UpperBoundMetadata(metadata, cmp.Or(result.UpperBoundReason, usage.BillingUpperBoundReason))
	}
	out := cloneLogMetadata(metadata)
	out["billing_source"] = "provider_reported_cost"
	out["upstream_cost_usd"] = usage.UpstreamCostUSD
	return out
}

// UpperBoundMetadata labels a measured charge that priced receipt tokens at a
// conservative upper bound, such as tokens the provider did not attribute to a
// modality at the highest applicable modality price. It marks the charge as estimated without mutating metadata, keeps an
// existing estimate reason and billing source, and returns metadata unchanged
// for an empty reason.
func UpperBoundMetadata(metadata model.LogMetadata, reason string) model.LogMetadata {
	if reason == "" {
		return metadata
	}
	out := cloneLogMetadata(metadata)
	out["billing_estimated"] = true
	out[model.LogMetadataKeyEstimatedCharge] = true
	if existing, _ := out["billing_estimate_reason"].(string); existing == "" {
		out["billing_estimate_reason"] = reason
	}
	if _, sourced := out["billing_source"]; !sourced {
		out["billing_source"] = "provider_tokens_upper_bound"
	}
	return out
}
