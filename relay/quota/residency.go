package quota

import "math"

// withResidency folds the regional surcharge into the group ratio, which every
// price is multiplied by, so tokens, media units, flat generations and session time
// all pay it and a new kind of price cannot forget it. Every exported function that
// returns a charge calls it first; calling it again changes nothing. It takes no
// parameters. Returns: the input to price, which keeps the configured group ratio.
func (input ComputeInput) withResidency() ComputeInput {
	if input.residency != 0 {
		return input
	}
	input.residency = usableResidency(input.ResidencyMultiplier)
	input.configuredGroup = input.GroupRatio
	input.GroupRatio *= input.residency
	return input
}

// forReceiptModel applies the surcharge of the model that did the work, which can
// differ from the billed model's. Parameters: modelName is the receipt's model,
// empty for the billed one. Returns: the input to price that receipt with; input
// itself when the provider states no surcharge per model.
func (input ComputeInput) forReceiptModel(modelName string) ComputeInput {
	if modelName == "" || modelName == input.ModelName || input.ModelResidency == nil || input.residency == 0 {
		return input
	}
	input.residency = usableResidency(input.ModelResidency(modelName))
	input.GroupRatio = input.configuredGroup * input.residency
	return input
}

// surcharged states the folded surcharge in the audit fields of a finished result,
// so the recorded model ratio times the configured group ratio reproduces the
// charge. Parameters: result is priced with input. Returns: the result to report.
func (input ComputeInput) surcharged(result ComputeResult) ComputeResult {
	result.UsedModelRatio *= input.residency
	if result.ProcessingMultiplier == 0 && input.residency != 1 {
		result.ProcessingMultiplier = 1
	}
	result.ProcessingMultiplier *= input.residency
	return result
}

// usableResidency returns factor, or 1 when it states no surcharge. Parameters:
// factor is a configured multiplier.
func usableResidency(factor float64) float64 {
	if factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
		return 1
	}
	return factor
}

// BilledGroupRatio returns the factor for prices a caller calculates itself: the
// group ratio with the regional surcharge. It takes no parameters.
func (input ComputeInput) BilledGroupRatio() float64 { return input.withResidency().GroupRatio }
