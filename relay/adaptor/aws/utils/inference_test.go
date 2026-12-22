package utils

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOutputTokenLimitDoesNotWrap checks that a limit beyond 32 bits stays a large limit.
func TestOutputTokenLimitDoesNotWrap(t *testing.T) {
	for limit, want := range map[int]int32{
		1: 1, 4096: 4096, math.MaxInt32: math.MaxInt32, math.MaxInt32 + 1: math.MaxInt32,
		math.MaxInt64: math.MaxInt32, -1: -1, math.MinInt64: math.MinInt32,
	} {
		require.Equal(t, want, *OutputTokenLimit(limit), limit)
	}
}
