package pricing

import (
	"math"

	"github.com/Laisky/one-api/relay/adaptor"
)

// AudioSecondPrice returns what a tariff charges for one second of recorded input. A
// token price of audio takes precedence, because a tariff with both states the duration
// only for the audio endpoints. Parameter tariff may be nil. Returns: USD per second,
// zero without a usable duration price.
func AudioSecondPrice(tariff *adaptor.AudioPricingConfig) float64 {
	if tariff == nil || tariff.PromptRatio > 0 {
		return 0
	}
	price := tariff.UsdPerSecond
	if tariff.InputUnit == "seconds" {
		price = tariff.InputPriceUsd / tariff.InputPriceQuantity
	}
	if math.IsNaN(price) || math.IsInf(price, 0) || price < 0 {
		return 0
	}
	return price
}

// BillableAudioSeconds applies a tariff's minimum and increment to a duration.
// Parameters: tariff is the audio price and seconds the measured duration. Returns: the
// seconds to charge.
func BillableAudioSeconds(tariff *adaptor.AudioPricingConfig, seconds float64) float64 {
	seconds = max(seconds, tariff.MinimumBillableSeconds)
	if step := tariff.BillingIncrementSeconds; step > 0 {
		seconds = math.Ceil(seconds/step-1e-9) * step
	}
	return seconds
}
