package vertexai

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// vertexLiveTariff is one published Vertex AI Gemini Live API price row in USD
// per million tokens. visual is the shared image/video input price and
// videoOutput the avatar video output price; zero means not offered.
type vertexLiveTariff struct {
	text, audio, visual, outputText, outputAudio, videoOutput float64
	contextLength, maxOutput                                  int32
	inputs, outputs                                           []string
	description                                               string
}

// vertexLiveTariffs are the Vertex AI Live API prices of Live-only models.
// Source: https://cloud.google.com/vertex-ai/generative-ai/pricing (Gemini Live
// API rows, standard tier; no priority or flex price exists), read 2026-12-09
// and, for gemini-transcribe-live-1, 2026-12-22;
// availability from the model pages under
// https://docs.cloud.google.com/gemini/platform/models/gemini/. Text output
// includes reasoning, and transcripts bill as text output. Live Translate and
// Transcribe publish no text input price: their text (setup instructions) bills
// at the audio input price, the highest input rate, as the Developer API
// catalog does. Prices equal the Developer API's for the same model; the
// avatar video output price is Vertex-only.
var vertexLiveTariffs = map[string]vertexLiveTariff{
	"gemini-3.8-live": {text: 0.75, audio: 3.00, visual: 1.00, outputText: 4.50, outputAudio: 12.00, videoOutput: 1.00,
		contextLength: 131_072, maxOutput: 65_536,
		inputs: []string{"text", "image", "audio", "video"}, outputs: []string{"text", "audio", "video"},
		description: "Gemini 3.8 Live on the Vertex AI Live API (GA; regional locations us, eu, us-central1 and asia-south1, " +
			"no global endpoint). Audio is the only response modality; text arrives as output transcription. " +
			"Avatar video output bills at its own rate."},
	"gemini-live-2.5-flash-native-audio": {text: 0.50, audio: 3.00, visual: 3.00, outputText: 2.00, outputAudio: 12.00,
		contextLength: 128_000, maxOutput: 8_192,
		inputs: []string{"text", "image", "audio", "video"}, outputs: []string{"text", "audio"},
		description: "Gemini 2.5 Flash native audio on the Vertex AI Live API (GA, regional; Google retires it on " +
			"2026-12-13 in favor of gemini-3.8-live). Audio is the only response modality."},
	"gemini-3.5-live-translate-preview": {text: 3.50, audio: 3.50, outputText: 21.00, outputAudio: 21.00,
		contextLength: 131_072, maxOutput: 65_536,
		inputs: []string{"audio"}, outputs: []string{"text", "audio"},
		description: "Gemini 3.5 Live Translate preview on the Vertex AI Live API (global only): audio-to-audio speech translation."},
	"gemini-3.5-transcribe-live": {text: 3.50, audio: 3.50, outputText: 21.00,
		inputs: []string{"audio"}, outputs: []string{"text"},
		description: "Gemini 3.5 Transcribe Live on the Vertex AI Live API (GA; global, us and eu): text-only streaming transcription."},
	"gemini-transcribe-live-1": {text: 2.50, audio: 2.50, outputText: 15.00,
		contextLength: 32_768, maxOutput: 8_192,
		inputs: []string{"audio"}, outputs: []string{"text"},
		description: "Gemini Transcribe Live 1 on the Vertex AI Live API (GA; us and eu): text-only streaming transcription."},
}

// VertexLiveModelConfigs returns the verified Vertex AI Live tariffs as model
// configurations relative to the text input price: audio and image prompt
// ratios multiply text input, the audio completion ratio multiplies audio
// input, and video.output_token_ratio prices avatar video output. Parameters:
// none. Returns: a fresh map the caller owns.
func VertexLiveModelConfigs() map[string]adaptor.ModelConfig {
	configs := make(map[string]adaptor.ModelConfig, len(vertexLiveTariffs))
	for name, tariff := range vertexLiveTariffs {
		audio := &adaptor.AudioPricingConfig{PromptRatio: tariff.audio / tariff.text, PromptTokensPerSecond: 25}
		if tariff.outputAudio > 0 {
			audio.CompletionRatio = tariff.outputAudio / tariff.audio
			audio.CompletionTokensPerSecond = 25
		}
		cfg := adaptor.ModelConfig{
			Ratio:            tariff.text * ratio.MilliTokensUsd,
			CompletionRatio:  tariff.outputText / tariff.text,
			Audio:            audio,
			ContextLength:    tariff.contextLength,
			MaxOutputTokens:  tariff.maxOutput,
			InputModalities:  append([]string(nil), tariff.inputs...),
			OutputModalities: append([]string(nil), tariff.outputs...),
			Description:      tariff.description,
		}
		if tariff.visual > 0 {
			cfg.Image = &adaptor.ImagePricingConfig{PromptRatio: tariff.visual / tariff.text}
		}
		if tariff.videoOutput > 0 {
			cfg.Video = &adaptor.VideoPricingConfig{OutputTokenRatio: tariff.videoOutput / tariff.text}
		}
		configs[name] = cfg
	}
	return configs
}

// hasVertexLiveTariff reports whether Vertex publishes a Live price this
// adaptor bundles for model. Parameters: model is the mapped ID. Returns: true
// for the verified Live tariffs above.
func hasVertexLiveTariff(model string) bool {
	_, ok := vertexLiveTariffs[model]
	return ok
}
