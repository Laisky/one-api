package openai

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// gptLiveActiveUsdPerSecond and gptLiveStandbyUsdPerSecond are the published
// GPT-Live session-duration prices ($0.05 and $0.02 per minute), billed per
// second without rounding up to whole minutes and without a published minimum.
const (
	gptLiveActiveUsdPerSecond  = 0.05 / 60.0
	gptLiveStandbyUsdPerSecond = 0.02 / 60.0
)

// gptLiveDescriptionSuffix states the gateway transport and billing contract
// shared by every GPT-Live model.
const gptLiveDescriptionSuffix = " Served only over the WebSocket transport GET /v1/live/sessions " +
	"(Chat Completions, Responses, Realtime and Batch are not supported). Billed per second of session time: " +
	"$0.05/min active audio, $0.02/min standby (paused inference). The voice session has no token price; " +
	"delegated Responses backend usage is billed separately at the backend model's own price. " +
	"WebRTC and SIP transports are not supported by the gateway."

// liveModelRatios captures OpenAI's GPT-Live voice-session models. They carry
// no token ratio: a session is priced only by its duration (Audio.UsdPerSecond
// while active, Audio.PausedUsdPerSecond while standby), so a token receipt
// for these IDs is unpriced, never free. Hosts inheriting OpenAI's catalog do
// not serve the Live API (see nativeOnlyModelIDs).
// Sources verified 2026-12-22:
//   - https://developers.openai.com/api/docs/pricing.md#live-session-duration
//   - https://developers.openai.com/api/docs/models/gpt-live-1.2
//   - https://developers.openai.com/api/docs/models/gpt-live-1.1
//   - https://developers.openai.com/api/docs/models/gpt-live-1
var liveModelRatios = map[string]adaptor.ModelConfig{
	// gpt-live-1.2 (2026-12-18): video adds $0.02/min while the caller shares
	// video, but only over WebRTC, which the gateway does not serve; the
	// WebSocket transport carries no video, so no video surcharge is modeled.
	"gpt-live-1.2": gptLiveModelConfig("GPT-Live 1.2: realtime voice agent session with audio and text input (video input is WebRTC-only; its $0.02/min surcharge therefore never applies through the gateway)."),
	// gpt-live-1.1 (2026-11-19).
	"gpt-live-1.1": gptLiveModelConfig("GPT-Live 1.1: realtime voice agent session with audio and text input."),
	// gpt-live-1 (2026-09-10); its shutdown is recorded in openAILifecycleNotices.
	"gpt-live-1": gptLiveModelConfig("GPT-Live 1: realtime voice agent session with audio and text input."),
}

// gptLiveModelConfig returns the shared duration-priced GPT-Live entry.
// Parameters: description is the model-specific summary. Returns: a fresh
// configuration whose slices and audio block are not shared between models.
func gptLiveModelConfig(description string) adaptor.ModelConfig {
	return adaptor.ModelConfig{
		Audio: &adaptor.AudioPricingConfig{
			UsdPerSecond:       gptLiveActiveUsdPerSecond,
			PausedUsdPerSecond: gptLiveStandbyUsdPerSecond,
		},
		ContextLength:     128000,
		InputModalities:   []string{"audio", "text"},
		OutputModalities:  []string{"audio", "text"},
		SupportedFeatures: []string{"tools", "streaming"},
		Description:       description + gptLiveDescriptionSuffix,
	}
}
