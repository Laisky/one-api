package vertexai

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// vertexSpeechTariff holds the published prices of one Gemini text-to-speech model.
type vertexSpeechTariff struct {
	// text and audio are USD per million input text and output audio tokens.
	text, audio float64
	description string
}

// vertexSpeechTariffs lists the text-to-speech models of Vertex AI. The prices are the
// gross ones: until December 31, 2026 Google returns half of the price of both 3.8
// models as credits, which this catalog does not deduct, as for Google's other models.
// No price of cached input is published, so it costs as much as other input.
//
// Sources, read 2026-12-22:
//   - https://cloud.google.com/vertex-ai/generative-ai/pricing
//   - https://cloud.google.com/text-to-speech/pricing (3.1 and 2.5)
//   - https://docs.cloud.google.com/text-to-speech/docs/gemini-tts (retirement dates)
var vertexSpeechTariffs = map[string]vertexSpeechTariff{
	"gemini-3.8-flash-tts":              {1, 18, "Gemini 3.8 Flash TTS for expressive speech and long-form multi-speaker narration. Gross tariff; promotional credits are not deducted."},
	"gemini-3.8-flash-lite-tts":         {1, 12, "Gemini 3.8 Flash-Lite TTS for high-throughput, low-latency speech generation. Gross tariff; promotional credits are not deducted."},
	"gemini-3.1-flash-tts-preview":      {1, 20, "Gemini 3.1 Flash TTS preview; retires on February 28, 2027."},
	"gemini-2.5-flash-tts":              {0.5, 10, "Gemini 2.5 Flash TTS; retires on June 15, 2027."},
	"gemini-2.5-pro-tts":                {1, 20, "Gemini 2.5 Pro TTS; retires on June 15, 2027."},
	"gemini-2.5-flash-lite-preview-tts": {0.5, 10, "Gemini 2.5 Flash-Lite TTS preview, single speaker only; retires on January 28, 2027."},
}

// VertexSpeechModelConfigs returns the text-to-speech models of Vertex AI, which
// /v1/audio/speech serves. Parameters: none. Returns: a fresh map the caller owns.
func VertexSpeechModelConfigs() map[string]adaptor.ModelConfig {
	configs := make(map[string]adaptor.ModelConfig, len(vertexSpeechTariffs))
	for name, tariff := range vertexSpeechTariffs {
		configs[name] = adaptor.ModelConfig{
			Ratio:           tariff.text * ratio.MilliTokensUsd,
			CompletionRatio: tariff.audio / tariff.text,
			Audio: &adaptor.AudioPricingConfig{
				PromptRatio: 1, CompletionRatio: tariff.audio / tariff.text, CompletionTokensPerSecond: 25,
			},
			ContextLength:    8192,
			MaxOutputTokens:  16384,
			InputModalities:  []string{"text"},
			OutputModalities: []string{"audio"},
			Description:      tariff.description + " Available through /v1/audio/speech.",
		}
	}
	return configs
}
