package vertexai_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/pricing"
)

// TestVertexLiveModelsUseVertexTariff verifies that Vertex Live-only models
// resolve Vertex's own published Live tariff, never another host's. Expected
// values are the USD-per-million rows of the Vertex pricing page
// (https://cloud.google.com/vertex-ai/generative-ai/pricing, read 2026-12-09):
// Gemini 3.8 Live (non-global) $0.75 text / $3.00 audio / $1.00 video and
// image in, $4.50 text and $12.00 audio out, $1.00 avatar video out; Gemini
// 2.5 Flash Live $0.50 / $3.00 / $3.00 in, $2.00 / $12.00 out; Live Translate
// $3.50 audio in / $21.00 audio out; Transcribe Live $3.50 audio in / $21.00
// text out; Transcribe Live 1 $2.50 and $15.00 (read 2026-12-22). Live-only IDs Vertex publishes no price for still resolve nothing
// below the channel override. It accepts t and returns no values.
func TestVertexLiveModelsUseVertexTariff(t *testing.T) {
	relay.InitializeGlobalPricing()
	at := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)
	vertex := &vertexai.Adaptor{}
	usd := func(r float64) float64 { return r / ratio.MilliTokensUsd }
	for _, tc := range []struct {
		name                                                      string
		text, audio, visual, outputText, outputAudio, videoOutput float64
	}{
		{"gemini-3.8-live", 0.75, 3.00, 1.00, 4.50, 12.00, 1.00},
		{"gemini-live-2.5-flash-native-audio", 0.50, 3.00, 3.00, 2.00, 12.00, 0},
		{"gemini-3.5-live-translate-preview", 3.50, 3.50, 0, 21.00, 21.00, 0},
		{"gemini-3.5-transcribe-live", 3.50, 3.50, 0, 21.00, 0, 0},
		{"gemini-transcribe-live-1", 2.50, 2.50, 0, 15.00, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, adaptor.IsLiveOnlyGoogleModel(tc.name))
			require.False(t, adaptor.RequiresOperatorTariff(vertex, tc.name), "Vertex publishes this Live tariff")
			require.False(t, vertex.RequiresExplicitRealtimePricing(tc.name))
			cfg, found := pricing.ResolveModelConfig(tc.name, nil, vertex, at)
			require.True(t, found)
			text := usd(cfg.Ratio)
			require.InDelta(t, tc.text, text, 1e-9)
			require.InDelta(t, tc.outputText, text*cfg.CompletionRatio, 1e-9)
			require.NotNil(t, cfg.Audio)
			require.InDelta(t, tc.audio, text*cfg.Audio.PromptRatio, 1e-9)
			require.InDelta(t, tc.outputAudio, text*cfg.Audio.PromptRatio*cfg.Audio.CompletionRatio, 1e-9)
			if tc.visual > 0 {
				require.NotNil(t, cfg.Image)
				require.InDelta(t, tc.visual, text*cfg.Image.PromptRatio, 1e-9)
			} else {
				require.Nil(t, cfg.Image, "no visual input price is published")
			}
			videoRatio, priced := pricing.ResolveRealtimeVideoOutputRatio(tc.name, nil, vertex, at)
			require.Equal(t, tc.videoOutput > 0, priced)
			if priced {
				require.InDelta(t, tc.videoOutput, text*videoRatio, 1e-9)
				require.False(t, cfg.Video.HasData(), "the avatar rate never enables video-generation billing")
			}
		})
	}
	// Developer-only Live IDs have no Vertex tariff and never borrow the
	// Developer API price on Vertex.
	for _, name := range []string{"gemini-3.8-live-extended-thinking", "gemini-3.1-flash-live-preview", "gemini-3.5-transcribe-live-preview",
		"gemini-live-1", "gemini-4-live", "gemini-4-live-translate"} {
		require.True(t, adaptor.RequiresOperatorTariff(vertex, name), name)
		require.True(t, vertex.RequiresExplicitRealtimePricing(name), name)
		_, found := pricing.ResolveModelConfig(name, nil, vertex, at)
		require.False(t, found, "%s must not resolve another host's price on Vertex", name)
	}
	// Ordinary Vertex Gemini models keep their bundled defaults.
	require.False(t, adaptor.RequiresOperatorTariff(vertex, "gemini-3.8-flash"))
	_, found := pricing.ResolveModelConfig("gemini-3.8-flash", nil, vertex, at)
	require.True(t, found)
}
