package controller

import (
	"bytes"
	"encoding/binary"
	"math"
	"mime/multipart"
	"testing"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// transcriptionCase uploads a silent recording of two seconds. Parameters: t is the test,
// channel the channel type, name the model and saved the stored ratio, zero for a channel
// without prices. Returns: the case.
func transcriptionCase(t *testing.T, channel int, name string, saved float64) displayParityCase {
	t.Helper()
	const samples = 2 * 8000
	wav := append([]byte("RIFF\x00\x00\x00\x00WAVEfmt "), make([]byte, 20+8+samples)...)
	binary.LittleEndian.PutUint32(wav[4:], 36+samples)
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], 8000)
	binary.LittleEndian.PutUint32(wav[28:], 8000)
	binary.LittleEndian.PutUint16(wav[32:], 1)
	binary.LittleEndian.PutUint16(wav[34:], 8)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], samples)

	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	require.NoError(t, writer.WriteField("model", name))
	file, err := writer.CreateFormFile("file", "speech.wav")
	require.NoError(t, err)
	_, err = file.Write(wav)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	tc := displayParityCase{channelType: channel, models: name, clientModel: name, path: "/v1/audio/transcriptions", upstreamPath: "/v1/audio/transcriptions",
		body: form.String(), contentType: writer.FormDataContentType(), respond: jsonUpstream(`{"text":"hello"}`)}
	if saved != 0 {
		tc.configs = map[string]dbmodel.ModelConfigLocal{name: {Ratio: saved}}
	}
	return tc
}

// displayedDurationQuote returns what the price list says a recording of two seconds
// costs. Parameter info is the displayed entry. Returns: the quota.
func displayedDurationQuote(info ModelDisplayInfo) int64 {
	audio := info.AudioPricing
	seconds, price := math.Max(2, audio.MinimumBillableSeconds), audio.UsdPerSecond
	if audio.InputUnit == "seconds" {
		price = audio.InputPriceUsd / audio.InputPriceQuantity
	}
	return int64(math.Ceil(seconds*price*ratio.QuotaPerUsd - 1e-6))
}

// TestDisplayRelayParitySavedAudioRatio proves that a stored copy of a former or present
// default is listed and charged like the catalogue, also on a compatible channel, and that
// an operator's own ratio is listed at what the relay charges.
func TestDisplayRelayParitySavedAudioRatio(t *testing.T) {
	for _, tc := range []struct {
		name string
		tc   displayParityCase
		want int64
	}{
		{"groq catalogue", transcriptionCase(t, channeltype.Groq, "whisper-large-v3", 0), 155},
		{"groq former default", transcriptionCase(t, channeltype.Groq, "whisper-large-v3", 0.0555), 155},
		{"compatible catalogue", transcriptionCase(t, channeltype.OpenAICompatible, "whisper-large-v3-turbo", 0), 56},
		{"compatible former default", transcriptionCase(t, channeltype.OpenAICompatible, "whisper-large-v3-turbo", 0.02), 56},
		{"openai present default", transcriptionCase(t, channeltype.OpenAI, "whisper-1", 3), 100},
		{"mistral present default", transcriptionCase(t, channeltype.Mistral, "voxtral-mini-transcribe-2602", 0.05), 50},
		{"groq operator", transcriptionCase(t, channeltype.Groq, "whisper-large-v3", 0.06), 6},
		{"openai operator", transcriptionCase(t, channeltype.OpenAI, "whisper-1", 1), 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, tc.tc)
			requireDisplayParitySettled(t, res)
			require.Equal(t, tc.want, res.charge)
			require.Equal(t, tc.want, displayedDurationQuote(res.display), displayJSON(t, res.display))
		})
	}
}
