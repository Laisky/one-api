package model

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestSupersededAudioRatioIsNotAnOperatorPrice proves that a saved former default is left
// out of the prices that every relay and the price list read, and that everything the
// operator did decide stays. The stored text does not change.
func TestSupersededAudioRatioIsNotAnOperatorPrice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		channel int
		saved   string
		want    map[string]ModelConfigLocal
		ratios  map[string]float64
	}{
		{"groq", channeltype.Groq, `{"whisper-large-v3":{"ratio":0.0555},"whisper-large-v3-turbo":{"ratio":0.02},"llama":{"ratio":0.02}}`,
			map[string]ModelConfigLocal{"llama": {Ratio: 0.02}}, map[string]float64{"llama": 0.02}},
		{"other fields stay", channeltype.Groq, `{"whisper-large-v3":{"ratio":0.0555,"max_tokens":9}}`,
			map[string]ModelConfigLocal{"whisper-large-v3": {MaxTokens: 9}}, nil},
		{"rounded copy", channeltype.Zhipu, `{"glm-tts":{"ratio":4.761866666667}}`, map[string]ModelConfigLocal{}, nil},
		{"every provider's default on a compatible channel", channeltype.OpenAICompatible,
			`{"whisper-large-v3":{"ratio":0.0555},"hexgrad/Kokoro-82M":{"ratio":5},"glm-asr-2512":{"ratio":59.52333333333333}}`, map[string]ModelConfigLocal{}, nil},
		{"operator price", channeltype.Groq, `{"whisper-large-v3":{"ratio":0.05}}`,
			map[string]ModelConfigLocal{"whisper-large-v3": {Ratio: 0.05}}, map[string]float64{"whisper-large-v3": 0.05}},
		{"default of another provider", channeltype.DeepInfra, `{"hexgrad/Kokoro-82M":{"ratio":5}}`,
			map[string]ModelConfigLocal{"hexgrad/Kokoro-82M": {Ratio: 5}}, map[string]float64{"hexgrad/Kokoro-82M": 5}},
		{"own audio price", channeltype.Groq, `{"whisper-large-v3":{"ratio":0.0555,"audio":{"usd_per_second":0.001}}}`,
			map[string]ModelConfigLocal{"whisper-large-v3": {Ratio: 0.0555, Audio: &AudioPricingLocal{UsdPerSecond: 0.001}}}, map[string]float64{"whisper-large-v3": 0.0555}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := tc.saved
			channel := &Channel{Type: tc.channel, ModelConfigs: &saved}
			require.Equal(t, tc.want, channel.GetModelPriceConfigs())
			require.Equal(t, tc.ratios, channel.GetModelRatioFromConfigs())
			require.Equal(t, tc.saved, *channel.ModelConfigs)
			require.NoError(t, channel.validateModelPriceConfigs(channel.GetModelPriceConfigs()))
		})
	}
	windowed := map[string]ModelConfigLocal{"whisper-large-v3": {Ratio: 0.0555, TimeWindows: []TimeWindowLocal{{}}}}
	dropSupersededAudioRatios(channeltype.Groq, windowed)
	require.Equal(t, 0.0555, windowed["whisper-large-v3"].Ratio, "a schedule is the operator's")
}
