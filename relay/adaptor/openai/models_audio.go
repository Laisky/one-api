package openai

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

const (
	// miniTTSTokensPerSecond estimates the audio tokens of speech whose response
	// carries no usage. OpenAI estimated gpt-4o-mini-tts at $0.015 per minute, which
	// is 1,250 tokens at $12.00 per 1M; its assistant audio is 20 tokens per second
	// (https://developers.openai.com/api/docs/guides/realtime-costs).
	miniTTSTokensPerSecond = 1250.0 / 60
	// transcriptTokensPerSecond estimates the text tokens of a transcript without
	// usage. With 10 audio tokens per second it reproduces the published estimates of
	// $0.006 (gpt-4o-transcribe) and $0.003 (gpt-4o-mini-transcribe) per minute
	// (https://developers.openai.com/api/docs/pricing).
	transcriptTokensPerSecond = 4
)

// speechCharacterPricing returns the tariff of a speech model that OpenAI bills per
// 1M input characters. Parameter usd is that price.
func speechCharacterPricing(usd float64) *adaptor.AudioPricingConfig {
	return &adaptor.AudioPricingConfig{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: usd}
}

// audioModelRatios captures pricing and metadata for OpenAI audio (TTS / STT)
// models. These models route through dedicated /audio endpoints; modalities
// reflect the actual request envelope (TTS = text in / audio out, STT = audio
// in / text out) so capability surfaces can advertise them accurately.
// Source: https://platform.openai.com/docs/models/whisper-1, /tts-1, /gpt-4o-transcribe.
var audioModelRatios = map[string]adaptor.ModelConfig{
	"whisper-1": {
		Ratio:           6.0 * ratio.MilliTokensUsd,
		CompletionRatio: 1.0, // $0.006 per minute
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           16,
			CompletionRatio:       0,
			PromptTokensPerSecond: 10,
			UsdPerSecond:          0.0001,
			// The provider's duration receipts round up to whole seconds: 3.32 s bill 4 s
			// (https://developers.openai.com/api/reference/resources/audio/subresources/transcriptions/methods/create).
			BillingIncrementSeconds: 1,
		},
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"text"},
		// The only OpenAI transcription model accepting srt, vtt and verbose_json, and the
		// only one supporting timestamp_granularities[].
		Description: "Whisper v1: speech-to-text transcription model; the only one supporting srt/vtt/verbose_json response formats and word/segment timestamps.",
	},
	"tts-1": {
		Ratio:            15.0 * ratio.MilliTokensUsd,
		CompletionRatio:  1.0, // $15.00 per 1M characters
		Audio:            speechCharacterPricing(15),
		InputModalities:  []string{"text"},
		OutputModalities: []string{"audio"},
		Description:      "TTS-1: standard-quality text-to-speech model.",
	},
	"tts-1-1106": {
		Ratio:            15.0 * ratio.MilliTokensUsd,
		CompletionRatio:  1.0,
		Audio:            speechCharacterPricing(15),
		InputModalities:  []string{"text"},
		OutputModalities: []string{"audio"},
		Description:      "TTS-1 snapshot from 2023-11-06.",
	},
	"tts-1-hd": {
		Ratio:            30.0 * ratio.MilliTokensUsd,
		CompletionRatio:  1.0, // $30.00 per 1M characters
		Audio:            speechCharacterPricing(30),
		InputModalities:  []string{"text"},
		OutputModalities: []string{"audio"},
		Description:      "TTS-1 HD: higher-fidelity text-to-speech model.",
	},
	"tts-1-hd-1106": {
		Ratio:            30.0 * ratio.MilliTokensUsd,
		CompletionRatio:  1.0,
		Audio:            speechCharacterPricing(30),
		InputModalities:  []string{"text"},
		OutputModalities: []string{"audio"},
		Description:      "TTS-1 HD snapshot from 2023-11-06.",
	},
	"gpt-4o-transcribe": {
		Ratio:           2.5 * ratio.MilliTokensUsd,
		CompletionRatio: 4.0,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:               6.0 / 2.5,
			PromptTokensPerSecond:     10,
			CompletionTokensPerSecond: transcriptTokensPerSecond,
		},
		ContextLength:    16000,
		MaxOutputTokens:  2000,
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"text"},
		Description:      "GPT-4o transcribe: high-quality speech-to-text successor to Whisper; response_format json or text only (use whisper-1 for srt/vtt/verbose_json).",
	},
	// https://developers.openai.com/api/docs/models/gpt-4o-transcribe-diarize
	"gpt-4o-transcribe-diarize": {
		Ratio:           2.5 * ratio.MilliTokensUsd,
		CompletionRatio: 4.0,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:               6.0 / 2.5,
			PromptTokensPerSecond:     10,
			CompletionTokensPerSecond: transcriptTokensPerSecond,
		},
		ContextLength:    16000,
		MaxOutputTokens:  2000,
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"text"},
		Description:      "GPT-4o transcribe diarize: speech-to-text with speaker labels, only on /v1/audio/transcriptions; deprecated by OpenAI.",
	},
	"gpt-4o-mini-transcribe": {
		Ratio:           1.25 * ratio.MilliTokensUsd,
		CompletionRatio: 4.0,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:               3.0 / 1.25,
			PromptTokensPerSecond:     10,
			CompletionTokensPerSecond: transcriptTokensPerSecond,
		},
		ContextLength:    16000,
		MaxOutputTokens:  2000,
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"text"},
		Description:      "GPT-4o mini transcribe: cost-efficient speech-to-text model; response_format json or text only (use whisper-1 for srt/vtt/verbose_json).",
	},
	"gpt-4o-mini-tts": {
		Ratio:            0.6 * ratio.MilliTokensUsd,
		CompletionRatio:  20.0, // $0.60 input, $12.00 output per 1M tokens
		Audio:            &adaptor.AudioPricingConfig{CompletionTokensPerSecond: miniTTSTokensPerSecond},
		ContextLength:    2000,
		InputModalities:  []string{"text"},
		OutputModalities: []string{"audio"},
		Description:      "GPT-4o mini TTS: low-latency neural text-to-speech model.",
	},
	"gpt-4o-mini-tts-2025-12-15": {
		Ratio:            0.6 * ratio.MilliTokensUsd,
		CompletionRatio:  20.0,
		Audio:            &adaptor.AudioPricingConfig{CompletionTokensPerSecond: miniTTSTokensPerSecond},
		ContextLength:    2000,
		InputModalities:  []string{"text"},
		OutputModalities: []string{"audio"},
		Description:      "GPT-4o mini TTS snapshot from 2025-12-15.",
	},
	"gpt-audio-1.5": {
		Ratio:           2.5 * ratio.MilliTokensUsd,
		CompletionRatio: 10.0 / 2.5,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           32.0 / 2.5, // $32/$2.5 = 12.8x
			CompletionRatio:       2,          // $64/$32 = 2x
			PromptTokensPerSecond: 10,
		},
		ContextLength:               128000,
		MaxOutputTokens:             16384,
		InputModalities:             []string{"text", "audio"},
		OutputModalities:            []string{"text", "audio"},
		SupportedFeatures:           []string{"tools"},
		SupportedSamplingParameters: standardSamplingParameters(),
		Description:                 "GPT Audio 1.5: GA chat-completions audio model (text+audio in/out).",
	},
	"gpt-audio": {
		Ratio:           2.5 * ratio.MilliTokensUsd,
		CompletionRatio: 10.0 / 2.5,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           32.0 / 2.5,
			CompletionRatio:       2,
			PromptTokensPerSecond: 10,
		},
		ContextLength:               128000,
		MaxOutputTokens:             16384,
		InputModalities:             []string{"text", "audio"},
		OutputModalities:            []string{"text", "audio"},
		SupportedFeatures:           []string{"tools"},
		SupportedSamplingParameters: standardSamplingParameters(),
		Description:                 "GPT Audio: first GA audio chat-completions model.",
	},
	"gpt-audio-2025-08-28": {
		Ratio:           2.5 * ratio.MilliTokensUsd,
		CompletionRatio: 10.0 / 2.5,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           32.0 / 2.5,
			CompletionRatio:       2,
			PromptTokensPerSecond: 10,
		},
		ContextLength:               128000,
		MaxOutputTokens:             16384,
		InputModalities:             []string{"text", "audio"},
		OutputModalities:            []string{"text", "audio"},
		SupportedFeatures:           []string{"tools"},
		SupportedSamplingParameters: standardSamplingParameters(),
		Description:                 "GPT Audio snapshot from 2025-08-28 (initial GA release).",
	},
	"gpt-audio-mini": {
		Ratio:           0.6 * ratio.MilliTokensUsd,
		CompletionRatio: 2.4 / 0.6,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           10.0 / 0.6, // $10/$0.6 ≈ 16.67x
			CompletionRatio:       2,          // $20/$10 = 2x
			PromptTokensPerSecond: 10,
		},
		ContextLength:               128000,
		MaxOutputTokens:             16384,
		InputModalities:             []string{"text", "audio"},
		OutputModalities:            []string{"text", "audio"},
		SupportedFeatures:           []string{"tools"},
		SupportedSamplingParameters: standardSamplingParameters(),
		Description:                 "GPT Audio mini: cost-efficient audio chat model.",
	},
	"gpt-audio-mini-2025-12-15": {
		Ratio:           0.6 * ratio.MilliTokensUsd,
		CompletionRatio: 2.4 / 0.6,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           10.0 / 0.6,
			CompletionRatio:       2,
			PromptTokensPerSecond: 10,
		},
		ContextLength:               128000,
		MaxOutputTokens:             16384,
		InputModalities:             []string{"text", "audio"},
		OutputModalities:            []string{"text", "audio"},
		SupportedFeatures:           []string{"tools"},
		SupportedSamplingParameters: standardSamplingParameters(),
		Description:                 "GPT Audio mini snapshot from 2025-12-15.",
	},
	"gpt-audio-mini-2025-10-06": {
		Ratio:           0.6 * ratio.MilliTokensUsd,
		CompletionRatio: 2.4 / 0.6,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           10.0 / 0.6,
			CompletionRatio:       2,
			PromptTokensPerSecond: 10,
		},
		ContextLength:               128000,
		MaxOutputTokens:             16384,
		InputModalities:             []string{"text", "audio"},
		OutputModalities:            []string{"text", "audio"},
		SupportedFeatures:           []string{"tools"},
		SupportedSamplingParameters: standardSamplingParameters(),
		Description:                 "GPT Audio mini snapshot from 2025-10-06. (retires 2026-07-23; use gpt-audio-1.5)",
	},
	"gpt-transcribe": {
		Ratio:           7.5 * ratio.MilliTokensUsd,
		CompletionRatio: 1.0,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           16,
			CompletionRatio:       0,
			PromptTokensPerSecond: 10,
			UsdPerSecond:          0.0045 / 60,
		},
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"text"},
		// response_format is limited to json/text on /v1/audio/transcriptions; srt, vtt and
		// verbose_json are whisper-1 only. Upstream answers 400 unsupported_value otherwise.
		// Source: https://developers.openai.com/api/docs/models/gpt-transcribe
		Description: "GPT Transcribe: speech-to-text model for file and Realtime transcription; response_format json or text only (use whisper-1 for srt/vtt/verbose_json).",
	},
	"gpt-live-transcribe": {
		// RelayAudioHelper bills input duration as 10 synthetic audio tokens per second.
		// This ratio therefore resolves to the documented $0.017 per audio minute.
		Ratio:           28.333333333333333 * ratio.MilliTokensUsd,
		CompletionRatio: 1.0,
		Audio: &adaptor.AudioPricingConfig{
			PromptRatio:           16,
			CompletionRatio:       0,
			PromptTokensPerSecond: 10,
			UsdPerSecond:          0.017 / 60,
		},
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"text"},
		Description:      "GPT Live Transcribe: low-latency Realtime transcription model.",
	},
}
