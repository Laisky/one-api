package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common/helper"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// Facts about audio understanding, where a recording is billed as ordinary input
// tokens of the text tariff.
//
// Sources verified 2026-12-22:
//   - https://developers.openai.com/api/docs/pricing.md#audio-understanding
//   - https://developers.openai.com/api/docs/guides/audio-understanding.md#formats-and-limits
const (
	// audioInputTokensPerSecond is the billed rate, which already includes the
	// provider's audio multiplier.
	audioInputTokensPerSecond = 20
	// audioInputMaxTokens bills the longest recording the provider accepts, 20 minutes.
	audioInputMaxTokens = 20 * 60 * audioInputTokensPerSecond
	// audioInputMinBytesPerSecond is a bitrate (4 kbit/s) below that of any speech
	// codec in the accepted containers, so a payload's size bounds its duration.
	audioInputMinBytesPerSecond = 500
	// wavHeaderProbeBytes bounds how much of a WAV file is searched for its format.
	wavHeaderProbeBytes = 64 << 10
)

// chatAudioMediaTypes maps the format names of Chat Completions input_audio parts
// to the media types that Responses data URLs accept. Raw PCM is absent because
// Chat has no field for its sample rate.
var chatAudioMediaTypes = map[string]string{
	"wav":  "audio/wav",
	"mp3":  "audio/mpeg",
	"mpeg": "audio/mpeg",
	"mpga": "audio/mpeg",
	"m4a":  "audio/mp4",
	"mp4":  "audio/mp4",
	"webm": "audio/webm",
	"ogg":  "audio/ogg",
}

// MetersAudioInputAsTokens reports whether a native model bills recordings by the
// second at its ordinary input rate. Parameter name is the mapped model ID.
// Returns: true for models with audio understanding.
func MetersAudioInputAsTokens(name string) bool {
	return normalizedModelName(name) == gpt63Astra
}

// EstimateResponseAudioTokens returns the input tokens reserved for one Responses
// recording: 20 per second when its header or format states the duration, an
// upper bound from the payload size otherwise, and the 20-minute maximum for an
// uploaded file or an unreadable payload. Parameter part is an object with
// audio_url or file_id and an optional PCM format. Returns: a positive estimate.
func EstimateResponseAudioTokens(part map[string]any) int {
	audioURL, _ := part["audio_url"].(string)
	header, payload, ok := strings.Cut(strings.TrimSpace(audioURL), ",")
	if !ok || !strings.HasPrefix(strings.ToLower(header), "data:") {
		return audioInputMaxTokens
	}
	mediaType, _, _ := strings.Cut(strings.ToLower(header[len("data:"):]), ";")
	if format, ok := part["format"].(map[string]any); ok {
		if declared, ok := format["type"].(string); ok && declared != "" {
			mediaType = strings.ToLower(strings.TrimSpace(declared))
		}
		if rate, ok := format["sample_rate"].(float64); ok && mediaType == "audio/pcm" && rate > 0 {
			// The provider only accepts mono signed 16-bit PCM.
			return audioTokensForDuration(payload, 2*rate)
		}
	}
	return estimateEncodedAudioTokens(payload, mediaType)
}

// estimateEncodedAudioTokens estimates a base64 recording in a container format.
// Parameters: payload is the base64 text and mediaType its lower-case MIME type.
// Returns: a positive token estimate.
func estimateEncodedAudioTokens(payload, mediaType string) int {
	bytesPerSecond := float64(audioInputMinBytesPerSecond)
	if strings.Contains(mediaType, "wav") {
		if rate, ok := wavBytesPerSecond(payload); ok {
			bytesPerSecond = rate
		}
	}
	return audioTokensForDuration(payload, bytesPerSecond)
}

// audioTokensForDuration bills payload at bytesPerSecond, rounded up and limited
// to the longest accepted recording. Parameters: payload is base64 text and
// bytesPerSecond the positive decoded data rate. Returns: at least one token.
func audioTokensForDuration(payload string, bytesPerSecond float64) int {
	size := float64(base64.StdEncoding.DecodedLen(len(payload)))
	if size == 0 || bytesPerSecond <= 0 {
		return audioInputMaxTokens
	}
	tokens := math.Ceil(size / bytesPerSecond * audioInputTokensPerSecond)
	return int(min(max(tokens, 1), audioInputMaxTokens))
}

// wavBytesPerSecond reads the data rate of an uncompressed WAV recording. A
// compressed or inconsistent header is not trusted, because its declared rate
// would understate the duration. Parameter payload is the base64 file. Returns:
// the rate and true, or false when the header does not establish it.
func wavBytesPerSecond(payload string) (float64, bool) {
	probe := payload[:min(len(payload), base64.StdEncoding.EncodedLen(wavHeaderProbeBytes))]
	header, err := base64.StdEncoding.DecodeString(probe[:len(probe)/4*4])
	if err != nil {
		return 0, false
	}
	return WAVBytesPerSecond(header)
}

// WAVBytesPerSecond reads the data rate of an uncompressed WAV file. Parameter file
// is the file or its beginning. Returns: the rate and true, or false when the header
// does not establish it.
func WAVBytesPerSecond(file []byte) (float64, bool) {
	header := file[:min(len(file), wavHeaderProbeBytes)]
	if len(header) < 12 || string(header[:4]) != "RIFF" || string(header[8:12]) != "WAVE" {
		return 0, false
	}
	for offset := 12; offset+8 <= len(header); {
		declaredSize := binary.LittleEndian.Uint32(header[offset+4:])
		if uint64(declaredSize) > uint64(len(header)) {
			return 0, false // the format lies beyond the probed part
		}
		size, body := int(declaredSize), offset+8
		if string(header[offset:offset+4]) != "fmt " {
			offset = body + size + size%2
			continue
		}
		if size < 16 || body+16 > len(header) {
			return 0, false
		}
		encoding := binary.LittleEndian.Uint16(header[body:])
		channels := float64(binary.LittleEndian.Uint16(header[body+2:]))
		sampleRate := float64(binary.LittleEndian.Uint32(header[body+4:]))
		declared := float64(binary.LittleEndian.Uint32(header[body+8:]))
		bits := float64(binary.LittleEndian.Uint16(header[body+14:]))
		// 1 is integer PCM, 3 is IEEE float and 0xFFFE their extensible form.
		uncompressed := encoding == 1 || encoding == 3 || encoding == 0xFFFE
		if !uncompressed || declared == 0 || declared != channels*sampleRate*bits/8 {
			return 0, false
		}
		return declared, true
	}
	return 0, false
}

// EstimateVideoReadTokens returns the input tokens reserved for the media of a
// client-side video read, whose frames and soundtrack are inline data URLs.
// Parameters: output is the item's output object and countImage estimates one
// frame's data URL. Returns: the estimate, and false when output carries no media.
func EstimateVideoReadTokens(output any, countImage func(url string) int) (int, bool) {
	media, ok := output.(map[string]any)
	if !ok {
		return 0, false
	}
	frames, hasFrames := media["frames"].([]any)
	audio, hasAudio := media["audio"].(map[string]any)
	if !hasFrames && !hasAudio {
		return 0, false
	}
	total := 0
	for _, raw := range frames {
		if frame, ok := raw.(map[string]any); ok {
			imageURL, _ := frame["image_url"].(string)
			total += countImage(imageURL)
		}
	}
	if hasAudio {
		total += EstimateResponseAudioTokens(audio)
	}
	return total, true
}

// estimateChatAudioTokens estimates a Chat Completions recording for a model that
// bills audio by the second. Parameter audio is the part's payload and may be
// nil. Returns: a positive token estimate.
func estimateChatAudioTokens(audio *model.InputAudio) int {
	if audio == nil {
		return audioInputMaxTokens
	}
	return estimateEncodedAudioTokens(audio.Data, chatAudioMediaTypes[strings.ToLower(strings.TrimSpace(audio.Format))])
}

// countChatAudioTokens estimates the prompt tokens of one Chat Completions
// recording. Parameters: ctx carries the logger, audio is the part's payload, which
// may be nil, and name the mapped model ID. Returns: the estimate, zero for a
// payload that cannot be decoded.
func countChatAudioTokens(ctx context.Context, audio *model.InputAudio, name string) float64 {
	if MetersAudioInputAsTokens(name) {
		return float64(estimateChatAudioTokens(audio))
	}
	lg := gmw.GetLogger(ctx)
	if audio == nil {
		return 0
	}
	recording, err := base64.StdEncoding.DecodeString(audio.Data)
	if err != nil {
		lg.Error("error decoding audio data", zap.Error(err))
		return 0
	}
	rate := pricing.DefaultAudioPromptTokensPerSecond
	if tariff, ok := pricing.ResolveAudioPricing(name, nil, &Adaptor{}, time.Time{}); ok && tariff.PromptTokensPerSecond > 0 {
		rate = tariff.PromptTokensPerSecond
	}
	tokens, err := helper.GetAudioTokens(ctx, bytes.NewReader(recording), rate)
	if err != nil {
		lg.Error("error counting audio tokens", zap.Error(err))
		return 0
	}
	return tokens
}

// CountMessageAudioTokens estimates the part of CountTokenMessages that is audio.
// Admission prices it apart from text. Parameters: ctx carries the logger, messages
// are the conversation and name is the mapped model ID. Returns: the tokens of all
// recordings, rounded up.
func CountMessageAudioTokens(ctx context.Context, messages []model.Message, name string) int {
	total := 0.0
	for _, message := range messages {
		for _, part := range message.ParseContent() {
			if part.Type == model.ContentTypeInputAudio {
				total += countChatAudioTokens(ctx, part.InputAudio, name)
			}
		}
	}
	return int(math.Ceil(total))
}

// MeasureRecordings returns the duration of the recordings of a prompt whose tariff
// sells them by the second. Parameters: ctx bounds the media probe and carries the
// logger, and recordings are base64 text, optionally as a data URL, or links. Returns:
// the sum of the measured durations, each rounded up to the whole seconds of a
// provider's receipt, and whether every recording was measured. A link is not followed:
// the provider may see another file.
func MeasureRecordings(ctx context.Context, recordings []string) (float64, bool) {
	lg := gmw.GetLogger(ctx)
	total, complete := 0.0, true
	for _, recording := range recordings {
		if header, payload, ok := strings.Cut(recording, ","); ok && strings.HasPrefix(header, "data:") {
			recording = payload
		}
		file, err := base64.StdEncoding.DecodeString(strings.TrimSpace(recording))
		seconds := 0.0
		if err == nil && len(file) > 0 {
			seconds, err = helper.GetAudioTokens(ctx, bytes.NewReader(file), 1)
		}
		if err != nil || seconds <= 0 {
			lg.Debug("recording cannot be measured; its duration is bounded by the model's context", zap.Error(err))
			complete = false
			continue
		}
		total += math.Ceil(seconds - 1e-3)
	}
	return total, complete
}

// validateChatAudioInput refuses Chat Completions recordings that cannot be sent
// to the Responses API, instead of dropping them from a paid request. Parameters:
// channel and name are the relay channel type and mapped model ID, and messages
// the caller's conversation. Returns: a client error for the first such part.
func validateChatAudioInput(channel int, name string, messages []model.Message) error {
	if channel != channeltype.OpenAI || !MetersAudioInputAsTokens(name) {
		return nil
	}
	for _, message := range messages {
		for _, recording := range chatRecordings(message.Content) {
			if recording == nil {
				return chatAudioIncomplete()
			}
			if _, err := chatAudioDataURL(recording); err != nil {
				return errors.Wrap(err, "validate Chat input_audio")
			}
		}
	}
	return nil
}

// chatRecordings returns the input_audio payloads of a Chat message, nil for one that is
// missing or no object. Parameters: content is the message content, typed or as decoded
// from JSON.
func chatRecordings(content any) []*model.InputAudio {
	var recordings []*model.InputAudio
	switch content := content.(type) {
	case []model.MessageContent:
		for _, part := range content {
			if part.Type == model.ContentTypeInputAudio {
				recordings = append(recordings, part.InputAudio)
			}
		}
	case []any:
		for _, raw := range content {
			part, _ := raw.(map[string]any)
			if part["type"] != model.ContentTypeInputAudio {
				continue
			}
			var recording *model.InputAudio
			if audio, ok := part["input_audio"].(map[string]any); ok {
				recording = &model.InputAudio{}
				recording.Data, _ = audio["data"].(string)
				recording.Format, _ = audio["format"].(string)
			}
			recordings = append(recordings, recording)
		}
	}
	return recordings
}

// chatAudioIncomplete returns the client error for a Chat recording without its
// payload. It takes no parameters.
func chatAudioIncomplete() error {
	return adaptor.UnbillableRequestControl(errors.New("input_audio requires data and format"))
}

// chatAudioDataURL converts a Chat Completions recording to the data URL that
// Responses accepts. Parameters: recording is the Chat payload. Returns: the URL, or a
// client error for missing data or a format that Responses cannot express.
func chatAudioDataURL(recording *model.InputAudio) (string, error) {
	data, format := strings.TrimSpace(recording.Data), strings.TrimSpace(recording.Format)
	if data == "" || format == "" {
		return "", chatAudioIncomplete()
	}
	mediaType, ok := chatAudioMediaTypes[strings.ToLower(format)]
	if !ok {
		return "", adaptor.UnbillableRequestControl(errors.New(
			"input_audio format is not supported for this model; use wav, mp3, m4a, webm or ogg"))
	}
	return "data:" + mediaType + ";base64," + data, nil
}

// lowerChatAudioInput rewrites converted Chat recordings to the Responses
// input_audio shape for models with audio understanding. Parameters: name is the
// mapped model ID and input the converted items, changed in place. Returns: a
// client error for a recording that Responses cannot express.
func lowerChatAudioInput(name string, input ResponseAPIInput) error {
	if !MetersAudioInputAsTokens(name) {
		return nil
	}
	for _, item := range input {
		message, ok := item.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := message["content"].([]map[string]any)
		if !ok {
			continue
		}
		for _, part := range parts {
			audio, exists := part["input_audio"]
			if part["type"] != model.ContentTypeInputAudio || !exists {
				continue
			}
			raw, err := json.Marshal(audio)
			if err != nil {
				return errors.Wrap(err, "encode Chat input_audio")
			}
			var recording model.InputAudio
			if err := json.Unmarshal(raw, &recording); err != nil {
				return errors.Wrap(err, "decode Chat input_audio")
			}
			audioURL, err := chatAudioDataURL(&recording)
			if err != nil {
				return errors.Wrap(err, "convert Chat input_audio")
			}
			delete(part, "input_audio")
			part["audio_url"] = audioURL
		}
	}
	return nil
}
