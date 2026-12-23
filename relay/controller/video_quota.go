package controller

import (
	"math/big"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/model"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
)

// videoQuota prices rendered seconds and input images exactly, without the extra unit that
// binary noise such as (0.40+0.01)*500000 would add. Parameters: perSecond, multiplier and
// duration price the output, perImage and images the input, and group is the price factor.
// Returns: the quota rounded up once, or an error for an invalid value or an overflow.
func videoQuota(perSecond, multiplier, duration, perImage float64, images int, group float64) (int64, error) {
	output, outputOK := decimalProduct(perSecond, multiplier, duration)
	input, inputOK := decimalProduct(perImage)
	factor, factorOK := decimalProduct(group, billingratio.QuotaPerUsd)
	if !outputOK || !inputOK || !factorOK {
		return 0, errors.New("video prices and group ratio must be finite and nonnegative")
	}
	if images < 0 || multiplier <= 0 || duration <= 0 {
		return 0, errors.New("invalid video billing quantities")
	}
	cost := output.Add(output, input.Mul(input, big.NewRat(int64(images), 1)))
	quota, ok := ceilQuota(cost.Mul(cost, factor))
	if !ok {
		return 0, errors.New("video charge exceeds supported quota range")
	}
	return quota, nil
}

// videoQuotaFromTotalDecimal prices a whole request from the provider's exact USD quote.
// Parameters: totalUsd is the original decimal quote and group the price factor. Returns:
// the quota rounded up, or a validation error.
func videoQuotaFromTotalDecimal(totalUsd string, group float64) (int64, error) {
	// Validate bounded decimal syntax before allocating arbitrary-precision
	// integers. Rat.SetString alone also accepts fractions and huge exponents.
	cost := strings.TrimSpace(totalUsd)
	positive, err := model.AsyncUpstreamCostQuota("1", cost)
	if err != nil || positive <= 0 {
		return 0, errors.New("invalid bounded decimal video quote")
	}
	factor, err := model.AsyncCostMultiplier(billingratio.QuotaPerUsd, group)
	if err != nil {
		return 0, errors.Wrap(err, "invalid video group multiplier")
	}
	return model.AsyncUpstreamCostQuota(factor, cost)
}

// videoQuotaFromTotal prices a whole request from a floating-point USD quote. Parameters:
// totalUsd is the quote and group the price factor. Returns: the quota rounded up, or a
// validation error.
func videoQuotaFromTotal(totalUsd, group float64) (int64, error) {
	return videoQuota(totalUsd, 1, 1, 0, 0, group)
}
