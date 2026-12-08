package jina

import (
	"math"
	"math/big"
	"strconv"

	"github.com/Laisky/errors/v2"
)

// MaxReceiptQuota is the same monetary representability ceiling used by
// admission. Reaching it requires an estimated-charge marker and reconciliation.
const MaxReceiptQuota int64 = 1 << 52

// ReceiptQuota prices nonnegative receipt evidence without reapplying admission's
// token-count limit. Large evidence must not be dropped or passed through an
// unchecked float-to-int conversion. Normal budgets reuse BudgetQuota exactly;
// larger evidence uses bounded decimal arithmetic. An unrepresentable positive
// cost returns the monetary ceiling AND an error, never a wrapped or zero fee.
func ReceiptQuota(input, output int, inputRatio, completionRatio, groupRatio float64) (int64, error) {
	if input < 0 || output < 0 {
		return 0, errors.New("negative Jina receipt evidence")
	}
	if input <= MaxBillingTokens && output <= MaxBillingTokens-input {
		amount, err := BudgetQuota(BillingBudget{Input: input, Output: output}, inputRatio, completionRatio, groupRatio)
		if err == nil {
			return amount, nil
		}
		// Distinguish invalid rates from an unrepresentable positive charge below.
	}
	rates := make([]*big.Rat, 3)
	for i, rate := range []float64{inputRatio, completionRatio, groupRatio} {
		if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
			return 0, errors.New("invalid Jina receipt billing rate")
		}
		value, ok := new(big.Rat).SetString(strconv.FormatFloat(rate, 'g', -1, 64))
		if !ok {
			return 0, errors.New("invalid Jina receipt decimal rate")
		}
		rates[i] = value
	}
	cost := new(big.Rat).Mul(new(big.Rat).SetInt64(int64(output)), rates[1])
	cost.Add(cost, new(big.Rat).SetInt64(int64(input)))
	cost.Mul(cost, rates[0])
	cost.Mul(cost, rates[2])
	if cost.Cmp(new(big.Rat).SetInt64(MaxReceiptQuota)) > 0 {
		return MaxReceiptQuota, errors.New("Jina receipt exceeds monetary range; reconciliation required")
	}
	units, remainder := new(big.Int), new(big.Int)
	units.QuoRem(cost.Num(), cost.Denom(), remainder)
	if remainder.Sign() > 0 {
		units.Add(units, big.NewInt(1))
	}
	return units.Int64(), nil
}

// ReceiptPart is one priced quantity of a receipt: Quantity multiplied by
// every factor in Factors (a token ratio, a completion multiplier, a USD unit
// price or the quota-per-USD rate). The group ratio is applied once on top.
type ReceiptPart struct {
	Quantity float64
	Factors  []float64
}

// WeightedReceiptQuota prices receipt evidence split into parts with different
// prices (for example text and image tokens of an embedding block) using the
// same checked decimal arithmetic as ReceiptQuota, rounding the sum up once.
// Parameters: parts are the priced quantities and groupRatio the group
// multiplier. It returns the quota, or an error for an invalid quantity or
// rate; an unrepresentable positive cost returns MaxReceiptQuota AND an error.
func WeightedReceiptQuota(parts []ReceiptPart, groupRatio float64) (int64, error) {
	group, err := decimalRate(groupRatio)
	if err != nil {
		return 0, errors.Wrap(err, "invalid Jina group ratio")
	}
	cost := new(big.Rat)
	for _, part := range parts {
		if part.Quantity == 0 {
			continue
		}
		term, err := decimalRate(part.Quantity)
		if err != nil {
			return 0, errors.Wrap(err, "invalid Jina receipt quantity")
		}
		for _, factor := range part.Factors {
			rate, err := decimalRate(factor)
			if err != nil {
				return 0, errors.Wrap(err, "invalid Jina receipt rate")
			}
			term.Mul(term, rate)
		}
		cost.Add(cost, term)
	}
	cost.Mul(cost, group)
	if cost.Cmp(new(big.Rat).SetInt64(MaxReceiptQuota)) > 0 {
		return MaxReceiptQuota, errors.New("Jina receipt exceeds monetary range; reconciliation required")
	}
	units, remainder := new(big.Int), new(big.Int)
	units.QuoRem(cost.Num(), cost.Denom(), remainder)
	if remainder.Sign() > 0 {
		units.Add(units, big.NewInt(1))
	}
	return units.Int64(), nil
}

// decimalRate parses a finite, nonnegative float's shortest decimal form into
// a rational, so float multiplication cannot underflow or cross a rounding
// boundary. It returns an error for NaN, infinite or negative values.
func decimalRate(value float64) (*big.Rat, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return nil, errors.New("Jina billing value must be finite and nonnegative")
	}
	rate, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 64))
	if !ok {
		return nil, errors.New("invalid Jina decimal billing value")
	}
	return rate, nil
}
