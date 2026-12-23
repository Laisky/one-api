package helper

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSaturatingAdd proves that a sum never wraps around.
func TestSaturatingAdd(t *testing.T) {
	require.EqualValues(t, 5, SaturatingAdd(2, 3))
	require.EqualValues(t, math.MaxInt64, SaturatingAdd(math.MaxInt64, 0))
	require.EqualValues(t, math.MaxInt64, SaturatingAdd(math.MaxInt64-1, 2))
	require.EqualValues(t, math.MaxInt64, SaturatingAdd(math.MaxInt64, math.MaxInt64))
}
