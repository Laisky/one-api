package controller

import (
	"encoding/base64"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestEveryAudioChannelChargesOrRefuses sends one speech or transcription request
// through every channel type that shares the audio relay, to a provider that answers 200
// without usage. The request either costs its published price, or the gateway refuses it
// before the provider hears of it: work without a price must never settle at zero. The
// text has 11 characters, and the recording lasts two seconds. The generated speech lasts
// 3.003 seconds, because the 44 header bytes of its file count too. 500,000 quota are
// 1 USD, and every charge is rounded up.
func TestEveryAudioChannelChargesOrRefuses(t *testing.T) {
	wav := string(silentWAV(t, 3))
	perSecond := &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{UsdPerSecond: 0.0001}}
	perMinute := &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{InputUnit: "seconds", InputPriceUsd: 0.006, InputPriceQuantity: 60}}
	free := &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6}}
	for _, tc := range []struct {
		name    string
		channel int
		model   string
		speech  bool
		config  *model.ModelConfigLocal
		want    int64
		// refused marks a model without any price, and free one whose price is stated as
		// zero.
		refused, free bool
	}{
		// Per character or byte.
		{name: "Azure TTS at $15 per 1M characters", channel: channeltype.Azure, model: "tts-1", speech: true, want: 83},
		{name: "Groq Orpheus at $22", channel: channeltype.Groq, model: "canopylabs/orpheus-v1-english", speech: true, want: 121},
		{name: "SiliconFlow CosyVoice at $7.15 per 1M bytes", channel: channeltype.SiliconFlow, model: "FunAudioLLM/CosyVoice2-0.5B", speech: true, want: 40},
		{name: "Together Sonic at $65", channel: channeltype.TogetherAI, model: "cartesia/sonic-3", speech: true, want: 358},
		{name: "Mistral Voxtral TTS at $13", channel: channeltype.Mistral, model: "voxtral-mini-tts-latest", speech: true, want: 72},
		// CNY 2 per 10,000 characters at 7 CNY per USD.
		{name: "Zhipu GLM-TTS", channel: channeltype.Zhipu, model: "glm-tts", speech: true, want: 158},
		{name: "DeepInfra Qwen3 TTS at $20", channel: channeltype.DeepInfra, model: "Qwen/Qwen3-TTS", speech: true, want: 110},
		{name: "DeepInfra MiMo promotion", channel: channeltype.DeepInfra, model: "XiaomiMiMo/MiMo-V2.5-tts", speech: true, free: true},
		{name: "Cloudflare Aura at $15", channel: channeltype.Cloudflare, model: "@cf/deepgram/aura-1", speech: true, want: 83},
		{name: "OpenAI-compatible TTS of the shared catalog", channel: channeltype.OpenAICompatible, model: "tts-1", speech: true, want: 83},
		// Per token: 4 tokens of text by the encoder of the tests at $0.60, and 63 tokens
		// of speech, at 20.83 per second, at $12.
		{name: "Azure mini TTS per token", channel: channeltype.Azure, model: "gpt-4o-mini-tts", speech: true, want: 380},
		{name: "OpenAI mini TTS snapshot", channel: channeltype.OpenAI, model: "gpt-4o-mini-tts-2025-03-20", speech: true, want: 380},
		// Per second of generated speech. MeloTTS costs $0.0002 per minute.
		{name: "Cloudflare MeloTTS per second", channel: channeltype.Cloudflare, model: "@cf/myshell-ai/melotts", speech: true, want: 6},
		{name: "operator speech per second", channel: channeltype.OpenAICompatible, model: "private-voice", speech: true, config: perSecond, want: 151},
		{name: "operator speech per minute", channel: channeltype.OpenAICompatible, model: "private-voice", speech: true, config: perMinute, want: 151},
		{name: "operator gives speech away", channel: channeltype.OpenAICompatible, model: "private-voice", speech: true, config: free, free: true},

		// Per second of the recording. Groq bills at least 10 seconds.
		{name: "Azure Whisper at $0.006 per minute", channel: channeltype.Azure, model: "whisper-1", want: 100},
		{name: "Groq Whisper at $0.04 per hour", channel: channeltype.Groq, model: "whisper-large-v3-turbo", want: 56},
		{name: "Together Whisper at $0.0015 per minute", channel: channeltype.TogetherAI, model: "openai/whisper-large-v3", want: 25},
		{name: "DeepInfra Whisper", channel: channeltype.DeepInfra, model: "openai/whisper-large-v3", want: 8},
		{name: "Mistral Voxtral Transcribe at $0.0035 per minute", channel: channeltype.Mistral, model: "voxtral-mini-transcribe-latest", want: 59},
		{name: "Mistral Voxtral Small at $0.004 per minute", channel: channeltype.Mistral, model: "voxtral-small-2507", want: 67},
		{name: "Zhipu GLM-ASR", channel: channeltype.Zhipu, model: "glm-asr-2512", want: 23},
		{name: "Z.AI GLM-ASR at $0.0024 per minute", channel: channeltype.Zai, model: "glm-asr-2512", want: 40},
		{name: "Cloudflare Whisper at $0.0005 per minute", channel: channeltype.Cloudflare, model: "@cf/openai/whisper", want: 9},
		{name: "OpenAI-compatible Whisper of the shared catalog", channel: channeltype.OpenAICompatible, model: "whisper-1", want: 100},
		{name: "Cohere Transcribe has no published price", channel: channeltype.Cohere, model: "cohere-transcribe-03-2026", refused: true},
		{name: "SiliconFlow SenseVoice, unknown to the catalog, at the default price", channel: channeltype.SiliconFlow, model: "FunAudioLLM/SenseVoiceSmall", want: 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := audioCall{channel: tc.channel, model: tc.model, config: tc.config, answer: audioAnswer(200, "application/json", `{"text":"hello world"}`)}
			if tc.speech {
				call.speech, call.answer = `"input":"hello world","response_format":"wav"`, audioAnswer(200, "audio/wav", wav)
				if tc.channel == channeltype.Mistral { // sends the file inside JSON
					call.answer = audioAnswer(200, "application/json", `{"audio_data":"`+base64.StdEncoding.EncodeToString([]byte(wav))+`"}`)
				}
			}
			got := call.relay(t)
			switch {
			case tc.refused:
				require.NotNil(t, got.err, "a model without a price is refused")
				require.True(t, adaptor.IsRequestPricingNotConfigured(got.err.RawError), "the operator's missing price is not the client's fault")
				require.Zero(t, got.calls, "the provider must not work for a request without a price")
				require.Zero(t, got.held)
				require.Zero(t, got.charged)
			case tc.free:
				require.Nil(t, got.err)
				require.Equal(t, 1, got.calls)
				require.Zero(t, got.charged)
			default:
				require.Nil(t, got.err)
				require.Equal(t, 1, got.calls)
				require.Equal(t, tc.want, got.charged)
				require.Equal(t, 1, got.logs)
				require.Positive(t, got.held, "the reservation comes first")
			}
		})
	}
}

// TestEveryCatalogAudioModelHasAPrice quotes and settles one audio request for every
// audio model of every channel type's catalog. A model that can reach the audio relay is
// charged, states that it is free, or is refused; the refused ones are listed here, so a
// new entry without a price is noticed.
func TestEveryCatalogAudioModelHasAPrice(t *testing.T) {
	var refused []string
	quoted := 0
	for channel := channeltype.Unknown + 1; channel < channeltype.Dummy; channel++ {
		provider := resolvePricingAdaptor(&metalib.Meta{ChannelType: channel, APIType: channeltype.ToAPIType(channel)})
		if provider == nil {
			continue
		}
		for name, cfg := range provider.GetDefaultModelPricing() {
			for modality, mode := range map[string]int{"speech": relaymode.AudioSpeech, "recording": relaymode.AudioTranscription} {
				if modality == "speech" && !slices.Contains(cfg.OutputModalities, "audio") || modality == "recording" && !slices.Contains(cfg.InputModalities, "audio") {
					continue
				}
				label := fmt.Sprintf("channel %d %s %s", channel, name, modality)
				input := quotautil.ComputeInput{ModelName: name, ModelRatio: provider.GetModelRatio(name), GroupRatio: 1, ResidencyMultiplier: 1, PricingAdaptor: provider, RequestTime: time.Now().UTC()}
				plan := newAudioPlan(mode, input, 1)
				plan.text, plan.seconds = "hello world", 2
				reserved, err := plan.quote()
				if adaptor.IsRequestPricingNotConfigured(err) || errors.Is(err, errAudioPerGeneration) {
					refused = append(refused, label)
					continue
				}
				require.NoError(t, err, label)
				quoted++
				settled, err := plan.settle(audioReceipt{complete: true, speechSeconds: 2})
				require.NoError(t, err, label)
				if plan.tariff != nil && plan.tariff.InputUnit != "" && plan.tariff.InputPriceUsd == 0 {
					continue
				}
				require.Positive(t, reserved.quota, label)
				require.Positive(t, settled.quota, label)
			}
		}
	}
	slices.Sort(refused)
	t.Logf("%d audio prices, refused: %q", quoted, refused)
	require.Greater(t, quoted, 100, "the sweep must reach the catalogs")
	// Cohere's native transcription models have no published production
	// per-recording price; every one requires an explicit channel audio tariff.
	// The others are not served by an audio endpoint: music and video are
	// sold per generation, and free chat models hear recordings only in chat.
	want := []string{fmt.Sprintf("channel %d nvidia/nemotron-3-nano-omni-30b-a3b-reasoning recording", channeltype.NVIDIA)}
	for _, name := range []string{"cohere-transcribe-03-2026", "cohere-transcribe-2.0", "cohere-transcribe-2.0-nano", "cohere-transcribe-arabic-07-2026"} {
		want = append(want, fmt.Sprintf("channel %d %s recording", channeltype.Cohere, name))
	}
	for _, other := range []string{"google/lyria-3-clip-preview speech", "google/lyria-3-pro-preview speech", "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free recording",
		"thinkingmachines/inkling-small:free recording", "thinkingmachines/inkling:free recording"} {
		want = append(want, fmt.Sprintf("channel %d %s", channeltype.OpenRouter, other))
	}
	for _, video := range []string{"grok-imagine-video-1.5", "grok-imagine-video-1.5-2026-05-30", "grok-imagine-video-1.5-preview"} {
		want = append(want, fmt.Sprintf("channel %d %s recording", channeltype.XAI, video))
	}
	require.ElementsMatch(t, want, refused)
}
