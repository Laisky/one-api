package relay

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/pricing"
)

// TestCatalogueRatioNeverReplacesAnAudioPrice proves for every model of every channel type
// that a channel which stored the bare ratio of the price list is not treated as having
// its own audio price, and that another number is.
func TestCatalogueRatioNeverReplacesAnAudioPrice(t *testing.T) {
	InitializeGlobalPricing()
	checked := 0
	for channel := 1; channel < channeltype.Dummy; channel++ {
		provider := GetAdaptor(channeltype.ToAPIType(channel))
		if provider == nil {
			continue
		}
		if aware, ok := provider.(adaptor.ChannelTypeAware); ok {
			aware.SetChannelType(channel)
		}
		for name, entry := range provider.GetDefaultModelPricing() {
			if entry.Audio == nil || entry.Ratio == 0 {
				continue
			}
			checked++
			saved := map[string]model.ModelConfigLocal{name: {Ratio: entry.Ratio}}
			require.False(t, pricing.AudioRatioOverride(name, saved, provider), "channel type %d, model %s", channel, name)
			saved[name] = model.ModelConfigLocal{Ratio: entry.Ratio * 1.01}
			require.True(t, pricing.AudioRatioOverride(name, saved, provider), "channel type %d, model %s", channel, name)
		}
	}
	require.Greater(t, checked, 50)
}
