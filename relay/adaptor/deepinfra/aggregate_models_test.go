package deepinfra

import (
	"testing"

	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/stretchr/testify/require"
)

func TestAdditionalEmbeddingAndTranscriptionCatalog(t *testing.T) {
	a := &Adaptor{}
	// https://deepinfra.com/google/embeddinggemma-2/api
	const embedding = "google/embeddinggemma-2"
	require.Contains(t, a.GetModelList(), embedding)
	cfg := ModelRatios[embedding]
	require.NotNil(t, cfg.Embedding)
	require.EqualValues(t, 8192, cfg.ContextLength)
	for _, v := range []float64{cfg.Embedding.TextTokenRatio, cfg.Embedding.ImageTokenRatio, cfg.Embedding.AudioTokenRatio, cfg.Embedding.VideoTokenRatio} {
		require.InDelta(t, 0.02, v/ratio.MilliTokensUsd, 1e-12)
	}
	url, err := a.GetRequestURL(&meta.Meta{Mode: relaymode.Embeddings, ActualModelName: embedding, BaseURL: "https://api.deepinfra.com"})
	require.NoError(t, err)
	require.Equal(t, "https://api.deepinfra.com/v1/openai/embeddings", url)

	// https://docs.deepinfra.com/apis/speech documents the explicit transcription route.
	for id, perSecond := range map[string]float64{
		"nvidia/NVIDIA-Nemotron-3.5-Transcribe-30B-A4B":      0.002 / 60,
		"salesforce-sovereign-intelligence/SOV-Transcribe-1": 0.00003333,
	} {
		t.Run(id, func(t *testing.T) {
			require.Contains(t, a.GetModelList(), id)
			cfg := ModelRatios[id]
			require.NotNil(t, cfg.Audio)
			require.Equal(t, "seconds", cfg.Audio.InputUnit)
			require.InDelta(t, perSecond, cfg.Audio.UsdPerSecond, 1e-12)
			m := &meta.Meta{Mode: relaymode.AudioTranscription, ActualModelName: id, BaseURL: "https://api.deepinfra.com"}
			got, err := a.GetRequestURL(m)
			require.NoError(t, err)
			require.Equal(t, "https://api.deepinfra.com/v1/openai/audio/transcriptions", got)
			m.Mode = relaymode.AudioTranslation
			_, err = a.GetRequestURL(m)
			require.Error(t, err)
		})
	}
}
