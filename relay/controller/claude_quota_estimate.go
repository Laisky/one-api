package controller

import (
	"math"

	"github.com/Laisky/errors/v2"
)

// checkedClaudeQuotaEstimate retains the existing floating tariff arithmetic
// and truncation while rejecting invalid or unrepresentable token/quota sums.
// Callers retain their separate ordinary-admission or MCP minimum semantics.
func checkedClaudeQuotaEstimate(promptTokens, maxTokens int, ratio, completionRatio float64) (int64, error) {
	return checkedFlatQuotaEstimate(promptTokens, maxTokens, ratio, ratio, completionRatio)
}

// checkedFlatQuotaEstimate computes one token allowance using separate input
// and output prices. Premium cache-read quotes round up like Chat admission.
func checkedFlatQuotaEstimate(promptTokens, maxTokens int, ratio, promptRate, completionRatio float64) (int64, error) {
	if promptTokens < 0 {
		return 0, errors.New("invalid Claude prompt token estimate")
	}
	for _, value := range []float64{ratio, promptRate, completionRatio} {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return 0, errors.New("invalid Claude quota ratio")
		}
	}
	total := float64(promptTokens) * promptRate
	if maxTokens > 0 {
		total += float64(maxTokens) * ratio * completionRatio
	}
	if promptRate > ratio && promptTokens > 0 {
		total = math.Ceil(total)
	}
	// float64(MaxInt64) rounds to 2^63, which cannot be converted to int64.
	if math.IsNaN(total) || math.IsInf(total, 0) || total < 0 || total >= float64(math.MaxInt64) {
		return 0, errors.New("Claude quota estimate exceeds integer range")
	}
	return int64(total), nil
}
