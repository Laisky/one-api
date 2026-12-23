package controller

import (
	"encoding/json"
	"math"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/model"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// unsettledRealtimeWork distinguishes missing evidence from explicit idle/zero usage.
// Cache-allocation uncertainty retains measured receipts, not a fabricated empty
// session. Corrected terminal receipts clear their keyed usage gaps. A session that was
// not followed at all counts as one unreported response unless it has usage.
// Parameters: usage is the finished session. Returns: its responses without final usage.
func unsettledRealtimeWork(usage *rmodel.Usage) realtime.Unsettled {
	switch {
	case usage == nil:
		return realtime.Unsettled{Acknowledged: 1}
	case usage.Realtime != nil:
		ledger := usage.Realtime
		work := ledger.Unsettled()
		if work == (realtime.Unsettled{}) && len(ledger.Records) == 0 && len(ledger.Issues) > 0 {
			work.Acknowledged = 1
		}
		return work
	case usage.RealtimeUnsettled != nil:
		return *usage.RealtimeUnsettled
	case usage.PromptTokens == 0 && usage.CompletionTokens == 0:
		return realtime.Unsettled{Acknowledged: 1}
	}
	return realtime.Unsettled{}
}

// retainRealtimeEstimate reports whether a finished session has work without final
// usage. Parameters: usage is the session, nil when nothing is known about it.
func retainRealtimeEstimate(usage *rmodel.Usage) bool {
	return unsettledRealtimeWork(usage) != realtime.Unsettled{}
}

// computeRealtimeSessionQuota prices a session once. quota.Compute is the only place
// that decides the price of audio, for sessions with and without a ledger. Tokens of a
// session without a ledger that the provider does not attribute may all be audio, so
// they pay its price, like unattributed tokens of a ledger.
// Parameters: input holds the prices and the finished usage and lg, which may be nil,
// logs a charge that used an assumed price. Returns: the charge and its label.
func computeRealtimeSessionQuota(input quota.ComputeInput, lg glog.Logger) quota.ComputeResult {
	if input.Usage != nil && input.Usage.Realtime == nil {
		input.RequestAudio = rmodel.RequestAudio{Input: true, Output: true}
	}
	result := quota.Compute(input)
	if lg != nil && result.UpperBoundReason != "" && input.GroupRatio != 0 {
		lg.Warn("realtime usage lacks a price or a modality; charging an upper bound",
			zap.String("model", input.ModelName), zap.String("reason", result.UpperBoundReason))
	}
	if result.PromptTokens+result.CompletionTokens == 0 && (input.Usage == nil || input.Usage.Realtime == nil) {
		result.TotalQuota = 0
	}
	return result
}

// prepareRealtimeReceiptSettlement returns the final charge and immutable log
// metadata. Work without final usage is charged as an explicit estimate: responses
// that the provider started cost at least one estimate each, unless the known cost is
// higher, and each requested response that it never acknowledged costs one estimate on
// top, because no receipt can contain it. This neither erases known usage nor charges
// idle time. A wholly unpriceable receipt also keeps an estimate, and so does a native
// Live receipt with usage in a modality its tariff cannot price, whose measured
// tokens must never settle at zero. A charge that used a conservative modality
// price is labelled as an upper bound. Free groups stay free.
// Parameters: input holds the prices and the finished usage, estimate is the
// conservative price of one response and lg logs pricing details.
func prepareRealtimeReceiptSettlement(input quota.ComputeInput, estimate int64, lg glog.Logger) (quota.ComputeResult, model.LogMetadata) {
	result := computeRealtimeSessionQuota(input, lg)
	metadata := realtimeReceiptMetadata(input.Usage, result)
	if result.UpperBoundReason != "" && input.GroupRatio != 0 {
		metadata = relaycontroller.UpperBoundMetadata(metadata, result.UpperBoundReason)
	}
	if input.GroupRatio != 0 {
		metadata = labelRealtimeEstimates(metadata, input.Usage)
	}
	work := unsettledRealtimeWork(input.Usage)
	if work.Acknowledged == 0 && result.UnpricedUsage && (result.TotalQuota == 0 || result.UnpricedModality) {
		work.Acknowledged = 1
	}
	if work != (realtime.Unsettled{}) && input.GroupRatio != 0 {
		if metadata == nil {
			metadata = model.LogMetadata{}
		}
		metadata[model.LogMetadataKeyEstimatedCharge] = true
		metadata["realtime_billing_complete"] = false
		metadata["realtime_observed_quota"] = result.TotalQuota
		result.TotalQuota = max(result.TotalQuota, realtimeEstimates(estimate, work.Acknowledged))
		if work.Unacknowledged > 0 {
			metadata["billing_estimated"] = true
			metadata["billing_estimate_reason"] = realtime.ReasonUnacknowledgedResponse
			metadata["realtime_unacknowledged_responses"] = work.Unacknowledged
			result.TotalQuota += min(realtimeEstimates(estimate, work.Unacknowledged), math.MaxInt64-result.TotalQuota)
		}
	}
	return result, metadata
}

// realtimeEstimates prices responses without final usage. Parameters: estimate is the
// conservative price of one and count their number. Returns: the quota, which saturates
// instead of overflowing.
func realtimeEstimates(estimate int64, count int) int64 {
	if count <= 0 || estimate <= 0 {
		return 0
	}
	if estimate > math.MaxInt64/int64(count) {
		return math.MaxInt64
	}
	return estimate * int64(count)
}

// labelRealtimeEstimates marks a charge that contains durations the gateway measured
// itself because the provider reported none. Parameters: metadata is the log metadata and
// usage the priced session. Returns: metadata, changed only when an estimate was priced.
func labelRealtimeEstimates(metadata model.LogMetadata, usage *rmodel.Usage) model.LogMetadata {
	if usage == nil || usage.Realtime == nil {
		return metadata
	}
	for _, record := range usage.Realtime.Records {
		if record.Estimate == "" {
			continue
		}
		if metadata == nil {
			metadata = model.LogMetadata{}
		}
		metadata["billing_estimated"], metadata[model.LogMetadataKeyEstimatedCharge] = true, true
		metadata["billing_estimate_reason"] = record.Estimate
		metadata["realtime_billing_complete"] = false
		return metadata
	}
	return metadata
}

// realtimeReceiptMetadata returns bounded audit evidence and reconciliation
// status. Live receipts are all priced, but persistent logs contain counters,
// a digest and an explicitly labeled sample rather than an unbounded ledger.
func realtimeReceiptMetadata(usage *rmodel.Usage, result quota.ComputeResult) model.LogMetadata {
	if usage == nil || usage.Realtime == nil {
		return nil
	}
	audit := usage.Realtime.Audit()
	metadata := model.LogMetadata{"realtime_usage": audit,
		"realtime_billing_complete": len(result.BillingIssues) == 0 && !usage.Realtime.HasUsageGap()}
	if len(result.BillingIssues) > 0 {
		metadata["realtime_billing_issues"] = append([]string(nil), result.BillingIssues...)
	}
	if result.UnpricedUsage {
		metadata["realtime_pricing_lower_bound"] = true
	}
	for _, record := range usage.Realtime.Records {
		// Tokens or cache reads without a modality are charged at the dearest one.
		// Explicitly labelled VIDEO output is a subset of OutputUnallocated with its
		// own tariff; an unpriced video rate already sets UnpricedUsage.
		if record.Tokens.Unallocated > 0 || record.Tokens.OutputUnallocated > record.Tokens.OutputVideo || record.Tokens.CachedUnallocated > 0 {
			metadata["realtime_pricing_upper_bound"] = true
			break
		}
	}
	// Enforce an encoded-byte budget as well as collection limits. Escaping a
	// control character can expand one byte to six; leave ample TEXT headroom
	// for the rest of the billing pipeline's metadata. Counters/digest survive.
	if data, err := json.Marshal(metadata); err != nil || len(data) > 24*1024 {
		audit.SampleRecords = nil
		audit.SampleTruncated = audit.ReceiptCount > 0
		audit.Issues = nil
		metadata["realtime_usage"] = audit
		metadata["realtime_audit_detail_truncated"] = true
		metadata["realtime_billing_issues"] = []string{"audit detail exceeded the metadata budget; inspect billing diagnostics"}
	}
	return metadata
}
