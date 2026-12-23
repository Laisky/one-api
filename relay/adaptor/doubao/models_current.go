package doubao

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// arkAudioInputRatio is what Ark charges for an audio input token as a multiple of a text
// one, on every model that has an audio input price.
const arkAudioInputRatio = 15.0

// arkBand is Ark's price of one input-length band, in CNY per million tokens.
type arkBand struct {
	input, cached, output float64
}

// currentArkModels returns the Ark models that opened between February and December
// 2026 and are not in doubaoModels, by their dated model IDs. An endpoint (ep-...) can
// route to any of them, and its charge follows the model that the answer names, so each
// model on Ark's list needs its price here. Ark's price page lists families, not dated
// IDs. Sources checked 2026-12-22:
// https://docs.volcengine.com/docs/ark/model-list
// https://docs.volcengine.com/docs/ark/model-pricing
func currentArkModels() map[string]adaptor.ModelConfig {
	text := []string{"text"}
	vision := []string{"text", "image"}
	multimodal := []string{"text", "image", "video"}
	reasoning := []string{"tools", "reasoning"}
	structured := []string{"tools", "reasoning", "structured_outputs"}

	turbo := func(description string) adaptor.ModelConfig {
		return withArkAudio(arkChatConfig(3, .15, 15, 1024000, 256000, multimodal, structured, description))
	}
	character := func(description string) adaptor.ModelConfig {
		return withArkBands(arkChatConfig(.8, .16, 2, 128000, 32000, text, nil, description), arkBand{1.2, .16, 6})
	}
	models := map[string]adaptor.ModelConfig{
		"doubao-seed-2-2-turbo-261215": turbo("Seed 2.2 Turbo December snapshot with 1024K context."),
		"coze-2-2-turbo-261215":        turbo("Coze 2.2 Turbo December snapshot with 1024K context."),
		"doubao-seed-2-0-pro-260215": withArkBands(arkChatConfig(3.2, .64, 16, 256000, 128000, multimodal, structured,
			"Seed 2.0 Pro February snapshot; Ark ends its service on 2027-01-22."), arkBand{4.8, .96, 24}, arkBand{9.6, 1.92, 48}),
		"doubao-seed-2-0-lite-260428": withArkAudio(withArkBands(arkChatConfig(.6, .12, 3.6, 256000, 128000, multimodal, structured,
			"Seed 2.0 Lite April snapshot with long-term support."), arkBand{.9, .18, 5.4}, arkBand{1.8, .36, 10.8})),
		"doubao-seed-2-0-mini-260428": withArkAudio(withArkBands(arkChatConfig(.2, .04, 2, 256000, 128000, multimodal, structured,
			"Seed 2.0 Mini April snapshot with long-term support."), arkBand{.4, .08, 4}, arkBand{.8, .16, 8})),
		"doubao-seed-character-260628": character("Role-play model, June snapshot."),
		"doubao-seed-character-251128": character("Role-play model, November 2025 snapshot."),
		"glm-5-4-261123":               arkChatConfig(8, 2, 28, 1024000, 128000, vision, reasoning, "Ark-hosted GLM-5.4 November snapshot."),
	}
	for _, release := range []string{"261214", "261017", "260910"} {
		models["deepseek-v4-1-flash-"+release] = withArkPeakHours(arkChatConfig(1, .02, 4, 1024000, 384000, vision, structured,
			"Ark-hosted DeepSeek V4.1 Flash snapshot."), arkBand{2, .04, 8})
	}
	for _, release := range []string{"261214", "261017"} {
		models["deepseek-v4-1-flash-economy-"+release] = withArkPeakHours(arkChatConfig(.8, .016, 3.2, 1024000, 384000, vision, structured,
			"Ark-hosted DeepSeek V4.1 Flash economy snapshot."), arkBand{1.6, .032, 6.4})
	}
	return models
}

// withArkBands adds the prices of prompts above 32K and above 128K tokens. Parameters: cfg
// holds the price of shorter prompts, and bands are the prices of the next bands in
// ascending order. Returns: cfg with its tiers.
func withArkBands(cfg adaptor.ModelConfig, bands ...arkBand) adaptor.ModelConfig {
	thresholds := []int{32001, 128001}
	for index, band := range bands {
		cfg.Tiers = append(cfg.Tiers, adaptor.ModelRatioTier{Ratio: band.input * ratio.MilliTokensRmb, CompletionRatio: band.output / band.input,
			CachedInputRatio: band.cached * ratio.MilliTokensRmb, InputTokenThreshold: thresholds[index]})
	}
	return cfg
}

// withArkAudio adds the audio input modality and its price. Parameters: cfg is a chat
// configuration. Returns: cfg with audio input.
func withArkAudio(cfg adaptor.ModelConfig) adaptor.ModelConfig {
	cfg.InputModalities = append(cfg.InputModalities, "audio")
	cfg.Audio = &adaptor.AudioPricingConfig{PromptRatio: arkAudioInputRatio}
	return cfg
}

// withArkPeakHours adds the peak price of Ark's DeepSeek V4.1 Flash models, which applies
// on weekdays from 09:00 to 12:00 and from 14:00 to 18:00 Beijing time. Ark applies the
// price of the moment a request completes, and this gateway that of the moment it starts,
// so each window opens an hour early: a request that starts before the peak and ends in it
// is not charged too little. Parameters: cfg holds the off-peak price and peak the peak
// one. Returns: cfg with its time window.
func withArkPeakHours(cfg adaptor.ModelConfig, peak arkBand) adaptor.ModelConfig {
	cfg.TimeWindows = []adaptor.TimeWindow{{
		Name: "ark-peak", TimeZone: "Asia/Shanghai", DaysOfWeek: []int{1, 2, 3, 4, 5},
		Ranges: []adaptor.ClockRange{{Start: "08:00", End: "12:00"}, {Start: "13:00", End: "18:00"}},
		Overlay: adaptor.ModelConfig{Ratio: peak.input * ratio.MilliTokensRmb, CompletionRatio: peak.output / peak.input,
			CachedInputRatio: peak.cached * ratio.MilliTokensRmb},
	}}
	return cfg
}
