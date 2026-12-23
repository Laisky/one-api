package model

import (
	"math"
	"reflect"

	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// supersededAudioRatios lists the audio ratios that earlier releases shipped for a
// channel type and that differ from the present catalogue. "Load defaults" stored these
// numbers in channels without any decision of the operator, and some of them were never a
// price in the unit that the audio relay applies. A ratio of the present catalogue needs
// no row, because pricing.AudioRatioOverride recognizes it. Add a row when a catalogue
// entry of a model with an audio price gets another ratio.
var supersededAudioRatios = map[int]map[string]float64{
	// Until 2026-05-18: USD per hour, written as if it were USD per 1M tokens.
	channeltype.Groq: {
		"whisper-large-v3":       0.111 * ratio.MilliTokensUsd,
		"whisper-large-v3-turbo": 0.04 * ratio.MilliTokensUsd,
	},
	// Until 2026-11-19: placeholders from before the provider published its prices.
	channeltype.Zhipu: {
		"glm-asr-2512": 0.5 / 600 * ratio.QuotaPerRMB,
		"glm-tts":      0.2 / 3000 * ratio.QuotaPerRMB,
	},
	// Until 2026-10-12 and 2026-11-19: prices per character that the providers changed.
	channeltype.TogetherAI: {"hexgrad/Kokoro-82M": 10 * ratio.MilliTokensUsd},
	channeltype.DeepInfra:  {"hexgrad/Kokoro-82M": 0.62 * ratio.MilliTokensUsd},
}

// dropSupersededAudioRatios removes saved ratios that only repeat a former default, so
// that the catalogue prices these models. An entry with audio prices or time windows of
// its own is the operator's and stays. Parameters: channelType selects the shipped
// defaults, where a compatible channel can hold those of every provider, and configs are
// the parsed channel prices, which are changed in place.
func dropSupersededAudioRatios(channelType int, configs map[string]ModelConfigLocal) {
	if len(configs) == 0 {
		return
	}
	drop := func(defaults map[string]float64) {
		for name, former := range defaults {
			config, ok := configs[name]
			if !ok || config.Audio != nil || len(config.TimeWindows) > 0 || math.Abs(config.Ratio-former) > former*1e-9 {
				continue
			}
			config.Ratio = 0
			if reflect.ValueOf(config).IsZero() {
				delete(configs, name) // an entry without any field is invalid
				continue
			}
			configs[name] = config
		}
	}
	if !channeltype.IsOpenAICompatible(channelType) {
		drop(supersededAudioRatios[channelType])
		return
	}
	for _, defaults := range supersededAudioRatios {
		drop(defaults)
	}
}
