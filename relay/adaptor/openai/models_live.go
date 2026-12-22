package openai

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// gptLiveActiveUsdPerSecond and gptLiveStandbyUsdPerSecond are the published
// GPT-Live session-duration prices ($0.05 and $0.02 per minute), billed per
// second without rounding up to whole minutes and without a published minimum.
// gptLiveVideoInputUsdPerSecond is gpt-live-1.2's video-input surcharge: "the
// $0.07 per minute video rate includes $0.05 for audio and $0.02 for video".
const (
	gptLiveActiveUsdPerSecond     = 0.05 / 60.0
	gptLiveStandbyUsdPerSecond    = 0.02 / 60.0
	gptLiveVideoInputUsdPerSecond = 0.02 / 60.0
)

// gptLiveDescriptionSuffix states the gateway transport and billing contract
// shared by every GPT-Live model.
const gptLiveDescriptionSuffix = " Served over the WebSocket transport (GET /v1/live/sessions) and WebRTC session creation " +
	"(POST /v1/live/sessions, metered through a server-side sideband); SIP, Chat Completions, Responses, Realtime and Batch " +
	"are not supported. Billed per second of session time: $0.05/min active audio, $0.02/min standby (paused inference). " +
	"The voice session has no token price; delegated Responses backend usage is billed separately at the backend model's own price."

// liveModelRatios captures OpenAI's GPT-Live voice-session models. They carry
// no token ratio: a session is priced only by its duration (Audio.UsdPerSecond
// while active, Audio.PausedUsdPerSecond while standby, plus
// Audio.VideoInputUsdPerSecond for active seconds with video input), so a
// token receipt for these IDs is unpriced, never free. Hosts inheriting
// OpenAI's catalog do not serve the Live API (see nativeOnlyModelIDs).
// Sources verified 2026-12-22:
//   - https://developers.openai.com/api/docs/pricing.md#live-session-duration
//   - https://developers.openai.com/api/docs/models/gpt-live-1.2
//   - https://developers.openai.com/api/docs/models/gpt-live-1.1
//   - https://developers.openai.com/api/docs/models/gpt-live-1
var liveModelRatios = map[string]adaptor.ModelConfig{
	// gpt-live-1.2 (2026-12-18): video adds $0.02/min while the caller shares
	// video, which only WebRTC carries. OpenAI reports no video duration, so a
	// WebRTC session whose SDP answer accepts video bills the surcharge on
	// every active second, a labelled upper bound.
	"gpt-live-1.2": gptLiveVideoModelConfig("GPT-Live 1.2: realtime voice agent session with audio and text input, plus video input over WebRTC. " +
		"A WebRTC session whose SDP answer accepts video adds $0.02/min to every active second, an upper bound because OpenAI reports no video duration."),
	// gpt-live-1.1 (2026-11-19).
	"gpt-live-1.1": gptLiveModelConfig("GPT-Live 1.1: realtime voice agent session with audio and text input."),
	// gpt-live-1 (2026-09-10); its shutdown is recorded in openAILifecycleNotices.
	"gpt-live-1": gptLiveModelConfig("GPT-Live 1: realtime voice agent session with audio and text input."),
}

// gptLiveVideoModelConfig returns the shared GPT-Live entry for a model that
// accepts video input, adding the published video-input surcharge per active
// second. Parameters: description is the model-specific summary. Returns: a
// fresh configuration that is not shared with any other model.
func gptLiveVideoModelConfig(description string) adaptor.ModelConfig {
	cfg := gptLiveModelConfig(description)
	cfg.Audio.VideoInputUsdPerSecond = gptLiveVideoInputUsdPerSecond
	cfg.InputModalities = []string{"audio", "text", "video"}
	return cfg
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
