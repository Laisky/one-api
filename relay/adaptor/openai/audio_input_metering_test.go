package openai

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
)

// meteringWAV returns a WAV file as base64. Parameters: seconds is its length at
// rate mono 16-bit samples per second, declared the byte rate written to the
// header, encoding the format tag and extra a chunk placed before the format.
func meteringWAV(seconds, rate int, declared uint32, encoding uint16, extra []byte) string {
	data := make([]byte, seconds*rate*2)
	out := append([]byte("RIFF\x00\x00\x00\x00WAVE"), extra...)
	out = append(out, "fmt \x10\x00\x00\x00"...)
	out = binary.LittleEndian.AppendUint16(out, encoding)
	out = binary.LittleEndian.AppendUint16(out, 1)
	out = binary.LittleEndian.AppendUint32(out, uint32(rate))
	out = binary.LittleEndian.AppendUint32(out, declared)
	out = binary.LittleEndian.AppendUint16(out, 2)
	out = binary.LittleEndian.AppendUint16(out, 16)
	out = append(out, "data"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(data)))
	return base64.StdEncoding.EncodeToString(append(out, data...))
}

// TestEstimateResponseAudioTokens checks that a recording reserves 20 tokens per
// second when its length is known and never less than its real length otherwise.
func TestEstimateResponseAudioTokens(t *testing.T) {
	t.Parallel()
	list := []byte("LIST\x03\x00\x00\x00abc\x00")
	wav := func(payload string) map[string]any {
		return map[string]any{"audio_url": "data:audio/wav;base64," + payload}
	}
	raw := func(size int) string { return base64.StdEncoding.EncodeToString(make([]byte, size)) }
	pcm := func(size int, rate any) map[string]any {
		return map[string]any{"audio_url": "data:audio/pcm;base64," + raw(size), "format": map[string]any{"type": "audio/pcm", "sample_rate": rate}}
	}
	for name, tc := range map[string]struct {
		part     map[string]any
		min, max int
	}{
		"wav minute":                {wav(meteringWAV(60, 8000, 16000, 1, nil)), 1200, 1202},
		"wav after another chunk":   {wav(meteringWAV(60, 8000, 16000, 1, list)), 1200, 1202},
		"wav with a false rate":     {wav(meteringWAV(60, 8000, 160_000_000, 1, nil)), 24_000, 24_000},
		"compressed wav":            {wav(meteringWAV(60, 8000, 16000, 0x55, nil)), 24_000, 24_000},
		"wav beyond twenty minutes": {wav(meteringWAV(1500, 100, 200, 1, nil)), 24_000, 24_000},
		"pcm minute":                {pcm(60*2*16000, float64(16000)), 1200, 1201},
		"pcm without a rate":        {pcm(60*2*16000, nil), 24_000, 24_000},
		// 30 seconds of 64 kbit/s MP3 is 600 tokens; its size alone only bounds it.
		"mp3 by size":       {map[string]any{"audio_url": "data:audio/mpeg;base64," + raw(240_000)}, 9_600, 9_601},
		"tiny clip":         {map[string]any{"audio_url": "data:audio/ogg;base64," + raw(3)}, 1, 1},
		"empty clip":        {map[string]any{"audio_url": "data:audio/ogg;base64,"}, 24_000, 24_000},
		"uploaded file":     {map[string]any{"file_id": "file-1"}, 24_000, 24_000},
		"remote url":        {map[string]any{"audio_url": "https://example.com/clip.mp3"}, 24_000, 24_000},
		"malformed payload": {wav("!!!!not base64"), 1, 24_000},
	} {
		got := EstimateResponseAudioTokens(tc.part)
		require.GreaterOrEqual(t, got, max(tc.min, 1), name)
		require.LessOrEqual(t, got, tc.max, name)
	}
}

// TestEstimateVideoReadTokens checks the media of a client-side video read and
// that its diagnostic text is left to the ordinary counter.
func TestEstimateVideoReadTokens(t *testing.T) {
	t.Parallel()
	frames := []any{map[string]any{"image_url": "a"}, map[string]any{"image_url": "b"}}
	audio := map[string]any{"start_seconds": 1.0, "audio_url": "data:audio/wav;base64," + meteringWAV(2, 8000, 16000, 1, nil)}
	got, ok := EstimateVideoReadTokens(map[string]any{"frames": frames, "audio": audio}, func(string) int { return 400 })
	require.True(t, ok)
	require.InDelta(t, 840, got, 1)
	_, ok = EstimateVideoReadTokens("too large; ask for a shorter interval", nil)
	require.False(t, ok)
	_, ok = EstimateVideoReadTokens(map[string]any{"duration_seconds": 12.0}, nil)
	require.False(t, ok)
}

// TestChatAudioInputConversion checks that Chat recordings become the Responses
// shape for a model with audio understanding, are refused when Responses cannot
// express them, and keep the earlier shape for every other model.
func TestChatAudioInputConversion(t *testing.T) {
	t.Parallel()
	message := func(audio any) []model.Message {
		return []model.Message{{Role: "user", Content: []any{
			map[string]any{"type": "text", "text": "Who speaks?"}, map[string]any{"type": "input_audio", "input_audio": audio},
		}}}
	}
	convert := func(name string, audio any) (map[string]any, error) {
		request := &model.GeneralOpenAIRequest{Model: name, Messages: message(audio)}
		if err := validateChatAudioInput(channeltype.OpenAI, name, request.Messages); err != nil {
			return nil, err
		}
		converted := ConvertChatCompletionToResponseAPI(request)
		if err := lowerChatAudioInput(name, converted.Input); err != nil {
			return nil, err
		}
		return converted.Input[0].(map[string]any)["content"].([]map[string]any)[1], nil
	}
	for format, mediaType := range map[string]string{"wav": "audio/wav", "MP3": "audio/mpeg", "m4a": "audio/mp4", "webm": "audio/webm", "ogg": "audio/ogg"} {
		part, err := convert(gpt63Astra, map[string]any{"data": "AAAA", "format": format})
		require.NoError(t, err, format)
		require.Equal(t, map[string]any{"type": "input_audio", "audio_url": "data:" + mediaType + ";base64,AAAA"}, part)
	}
	for name, audio := range map[string]any{
		"pcm":     map[string]any{"data": "AAAA", "format": "pcm16"},
		"no data": map[string]any{"format": "wav"}, "no format": map[string]any{"data": "AAAA"}, "missing": nil,
	} {
		_, err := convert(gpt63Astra, audio)
		require.True(t, adaptor.IsUnbillableRequestControl(err), "%s: %v", name, err)
	}
	part, err := convert("gpt-6.2-astra", map[string]any{"data": "AAAA", "format": "pcm16"})
	require.NoError(t, err)
	require.Contains(t, part, "input_audio")

	clip := meteringWAV(60, 8000, 16000, 1, nil)
	counted := CountTokenMessages(context.Background(), message(map[string]any{"data": clip, "format": "wav"}), gpt63Astra)
	require.InDelta(t, 1215, counted, 15, "a minute of Chat audio is counted at 20 tokens per second")
}
