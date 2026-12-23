package ali

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
)

// TestUnlistedModelTakesTheDefaultPrice proves that a model outside the catalogue always
// has the default price, and not that of any catalogue entry.
func TestUnlistedModelTakesTheDefaultPrice(t *testing.T) {
	const unlisted = "model-outside-the-catalogue"
	var defaults adaptor.DefaultPricingMethods
	for range 32 { // the catalogue is a map, whose order differs from one range to the next
		require.Equal(t, defaults.GetModelRatio(unlisted), (&Adaptor{}).GetModelRatio(unlisted))
		require.Equal(t, defaults.GetCompletionRatio(unlisted), (&Adaptor{}).GetCompletionRatio(unlisted))
	}
}
