package gemini

import (
	"encoding/base64"
	"encoding/json"
	"image"
	_ "image/gif"  // Registers GIF dimensions for visual input bounds.
	_ "image/jpeg" // Registers JPEG dimensions for visual input bounds.
	_ "image/png"  // Registers PNG dimensions for visual input bounds.
	"math"
	"mime"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	_ "golang.org/x/image/webp" // Registers WebP dimensions for visual input bounds.

	"github.com/Laisky/one-api/relay/realtime"
)

// Conservative tokenization bounds used to fund Live work BEFORE forwarding it.
// Authoritative receipts replace these estimates; the bounds only have to be at
// least the provider's count. Sources:
//   - https://ai.google.dev/gemini-api/docs/tokens (audio 32 tokens/second;
//     images 258 tokens per 768x768 tile)
//   - https://ai.google.dev/gemini-api/docs/media-resolution (largest Gemini 3
//     per-image allowance: 2,240 tokens at ultra-high resolution)
//   - https://ai.google.dev/gemini-api/docs/live-guide (raw little-endian
//     16-bit PCM; input natively 16 kHz with audio/pcm;rate=N, output 24 kHz)
//
// Text never exceeds one token per UTF-8 byte, because byte-fallback tokenizers
// emit at most one token per byte.
const (
	liveAudioTokensPerSecond    = 32
	liveDefaultInputSampleRate  = 16000
	liveOutputSampleRate        = 24000
	liveImageTilePixels         = 768
	liveImageTileTokens         = 258
	liveImageTokenFloor         = 2240
	liveDefaultTurnOutputTokens = 3000
)

// estimateLiveClientFrame bounds the input tokens of one validated native client
// operation. Parameters: data is a frame from prepareLiveClientFrame.
// Returns: modality-specific input tokens, or an error wrapping
// realtime.ErrUnpriceableInput when the work cannot be bounded locally.
func estimateLiveClientFrame(data []byte) (realtime.Estimate, error) {
	root, err := liveObject(data)
	if err != nil {
		return realtime.Estimate{}, err
	}
	if raw := root["realtimeInput"]; raw != nil {
		return estimateLiveRealtimeInput(raw)
	}
	// clientContent turns, toolResponse results and setup carry Content parts.
	return estimateLiveContent(data)
}

// estimateLiveRealtimeInput bounds one realtimeInput object. Parameters: raw is
// its JSON value. Returns: input tokens; activity controls carry no input tokens.
func estimateLiveRealtimeInput(raw json.RawMessage) (realtime.Estimate, error) {
	var input struct {
		Text   *string          `json:"text"`
		Audio  *json.RawMessage `json:"audio"`
		Video  *json.RawMessage `json:"video"`
		Chunks []liveBlob       `json:"mediaChunks"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return realtime.Estimate{}, errors.Wrap(ErrLiveProtocol, "invalid realtime input")
	}
	var total realtime.Estimate
	if input.Text != nil {
		total.Text = int64(len(*input.Text))
	}
	blobs := append([]liveBlob(nil), input.Chunks...)
	for _, value := range []*json.RawMessage{input.Audio, input.Video} {
		if value == nil {
			continue
		}
		var blob liveBlob
		if err := json.Unmarshal(*value, &blob); err != nil {
			return realtime.Estimate{}, errors.Wrap(ErrLiveProtocol, "invalid realtime media")
		}
		blobs = append(blobs, blob)
	}
	for _, blob := range blobs {
		cost, err := estimateLiveBlob(blob, liveDefaultInputSampleRate)
		if err != nil {
			return realtime.Estimate{}, err
		}
		total = total.Add(cost)
	}
	return total, nil
}

// liveBlob is a native inline media object. Protobuf JSON accepts both the
// lowerCamelCase and original snake_case field names, so both are read.
type liveBlob struct {
	MimeType  string `json:"mimeType"`
	MimeSnake string `json:"mime_type"`
	Data      string `json:"data"`
}

// mime returns the declared media type. Parameters: none. Returns: either spelling.
func (b liveBlob) mime() string {
	if b.MimeType != "" {
		return b.MimeType
	}
	return b.MimeSnake
}

// estimateLiveBlob bounds one inline media object. Parameters: blob is the
// media and defaultRate is the PCM sample rate assumed without a rate
// parameter. Returns: input tokens or an unpriceable-input error. Unknown media
// types fail closed instead of being forwarded at an unbounded price.
func estimateLiveBlob(blob liveBlob, defaultRate int64) (realtime.Estimate, error) {
	mediaType, params, err := mime.ParseMediaType(blob.mime())
	if err != nil {
		return realtime.Estimate{}, errors.Wrap(realtime.ErrUnpriceableInput, "invalid inline media type")
	}
	decoded := base64DecodedBound(blob.Data)
	switch {
	case mediaType == "audio/pcm":
		rate := defaultRate
		if value, ok := params["rate"]; ok {
			rate, err = strconv.ParseInt(value, 10, 64)
			if err != nil || rate <= 0 {
				return realtime.Estimate{}, errors.Wrap(realtime.ErrUnpriceableInput, "invalid PCM sample rate")
			}
		}
		return realtime.Estimate{Audio: pcmTokens(decoded, rate)}, nil
	case strings.HasPrefix(mediaType, "image/"):
		tokens, err := imageTokens(blob.Data)
		if err != nil {
			return realtime.Estimate{}, err
		}
		return realtime.Estimate{Image: tokens}, nil
	case strings.HasPrefix(mediaType, "text/"):
		return realtime.Estimate{Text: decoded}, nil
	default:
		return realtime.Estimate{}, errors.Wrap(realtime.ErrUnpriceableInput, "unsupported inline media type")
	}
}

// base64DecodedBound returns an upper bound on the decoded size of data.
// Parameters: data is standard or URL-safe base64. Returns: a byte count.
func base64DecodedBound(data string) int64 {
	return (int64(len(data))/4 + 1) * 3
}

// pcmTokens bounds 16-bit mono PCM tokens. Parameters: size is the byte count
// and rate the declared sample rate. Returns: ceil(seconds * tokens/second).
// Multi-channel audio is shorter than assumed, so the bound stays conservative.
func pcmTokens(size, rate int64) int64 {
	tokens := math.Ceil(float64(size) * liveAudioTokensPerSecond / (2 * float64(rate)))
	if tokens >= math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(tokens)
}

// imageTokens bounds one image from its encoded dimensions. Parameters: data is
// base64 image bytes. Returns: tokens for every 768-pixel tile, never fewer than
// the largest per-image media-resolution allowance, or an unpriceable error.
func imageTokens(data string) (int64, error) {
	var config image.Config
	var err error
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		config, _, err = image.DecodeConfig(base64.NewDecoder(encoding, strings.NewReader(data)))
		if err == nil {
			break
		}
	}
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return 0, errors.Wrap(realtime.ErrUnpriceableInput, "image dimensions cannot be determined")
	}
	tiles := int64((config.Width+liveImageTilePixels-1)/liveImageTilePixels) *
		int64((config.Height+liveImageTilePixels-1)/liveImageTilePixels)
	return max(tiles*liveImageTileTokens, liveImageTokenFloor), nil
}

// estimateLiveContent bounds frames whose payload holds native Content: setup,
// clientContent and toolResponse. Media is interpreted only where Google's
// schema places it: Content.parts[] (Part.inline_data and Part.file_data) and
// FunctionResponse.parts[].inline_data, whether a FunctionResponse is a Part or
// a toolResponse entry. Free-form values such as FunctionResponse.response,
// FunctionCall.args, Part.part_metadata (google.protobuf.Struct) and function
// Schemas are application data, so keys that merely look like media there are
// priced as text. Every byte except schema-placed media data counts as text;
// provider-fetched file references fail closed. Schema source:
// https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/content.proto
// Parameters: data is validated JSON. Returns: input tokens or an error.
func estimateLiveContent(data []byte) (realtime.Estimate, error) {
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return realtime.Estimate{}, errors.Wrap(ErrLiveProtocol, "invalid Live content")
	}
	walk := &liveMediaWalk{}
	if setup, ok := root["setup"].(map[string]any); ok {
		if err := walk.content(liveField(setup, "systemInstruction", "system_instruction")); err != nil {
			return realtime.Estimate{}, err
		}
		if err := walk.avatar(setup["avatarConfig"]); err != nil {
			return realtime.Estimate{}, err
		}
	}
	if update, ok := root["contextUpdate"].(map[string]any); ok {
		if err := walk.content(update["systemInstruction"]); err != nil {
			return realtime.Estimate{}, err
		}
	}
	if client, ok := root["clientContent"].(map[string]any); ok {
		turns, _ := client["turns"].([]any)
		for _, turn := range turns {
			if err := walk.content(turn); err != nil {
				return realtime.Estimate{}, err
			}
		}
	}
	if tool, ok := root["toolResponse"].(map[string]any); ok {
		responses, _ := liveField(tool, "functionResponses", "function_responses").([]any)
		for _, response := range responses {
			if err := walk.functionResponse(response); err != nil {
				return realtime.Estimate{}, err
			}
		}
	}
	walk.media.Text += max(int64(len(data))-walk.mediaBytes, 0)
	return walk.media, nil
}

// liveMediaWalk accumulates schema-placed inline media while pricing the rest
// of a frame as text. Fields: media holds media tokens and mediaBytes the raw
// base64 excluded from text pricing.
type liveMediaWalk struct {
	media      realtime.Estimate
	mediaBytes int64
}

// liveField returns the first present protobuf JSON spelling of a field.
// Parameters: object is a decoded message and names its lowerCamelCase and
// original snake_case names. Returns: the value or nil.
func liveField(object map[string]any, names ...string) any {
	for _, name := range names {
		if value, ok := object[name]; ok {
			return value
		}
	}
	return nil
}

// content visits one Content message. Parameters: value is its decoded JSON.
// Returns: an error for unpriceable or malformed media in its parts.
func (w *liveMediaWalk) content(value any) error {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	parts, _ := object["parts"].([]any)
	for _, part := range parts {
		if err := w.part(part, true); err != nil {
			return err
		}
	}
	return nil
}

// avatar visits the portrait that a customized avatar is made from. Parameters: value is
// the decoded avatarConfig. Returns: an error for an image without readable dimensions.
func (w *liveMediaWalk) avatar(value any) error {
	config, _ := value.(map[string]any)
	custom, _ := config["customizedAvatar"].(map[string]any)
	data, _ := custom["imageData"].(string)
	if data == "" {
		return nil
	}
	tokens, err := imageTokens(data)
	if err != nil {
		return err
	}
	w.media = w.media.Add(realtime.Estimate{Image: tokens})
	w.mediaBytes += int64(len(data))
	return nil
}

// functionResponse visits one FunctionResponse. Its response Struct is text;
// only its parts carry media. Parameters: value is decoded JSON. Returns: an
// error for unpriceable or malformed media.
func (w *liveMediaWalk) functionResponse(value any) error {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	parts, _ := object["parts"].([]any)
	for _, part := range parts {
		if err := w.part(part, false); err != nil {
			return err
		}
	}
	return nil
}

// part visits a Part (content=true) or a FunctionResponsePart. Parameters:
// value is decoded JSON. Returns: an error for a provider-fetched file or
// unpriceable inline media; other fields stay text.
func (w *liveMediaWalk) part(value any, content bool) error {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	if liveField(object, "fileData", "file_data") != nil {
		return errors.Wrap(realtime.ErrUnpriceableInput, "provider-fetched file references cannot be priced before forwarding")
	}
	if inline := liveField(object, "inlineData", "inline_data"); inline != nil {
		blobObject, ok := inline.(map[string]any)
		if !ok {
			return errors.Wrap(ErrLiveProtocol, "invalid inline media")
		}
		blob := liveBlob{}
		blob.MimeType, _ = blobObject["mimeType"].(string)
		blob.MimeSnake, _ = blobObject["mime_type"].(string)
		blob.Data, _ = blobObject["data"].(string)
		cost, err := estimateLiveBlob(blob, liveDefaultInputSampleRate)
		if err != nil {
			return err
		}
		w.media = w.media.Add(cost)
		w.mediaBytes += int64(len(blob.Data))
	}
	if content {
		if response := liveField(object, "functionResponse", "function_response"); response != nil {
			return w.functionResponse(response)
		}
	}
	return nil
}

// estimateLiveServerOutput bounds the output streamed by one trusted server
// frame. Parameters: data is validated provider JSON. Returns: output tokens of
// model text, thoughts, audio, transcription and function calls in the frame.
// Hidden thinking is not on the wire; per-turn allowances and receipts cover it.
func estimateLiveServerOutput(data []byte) realtime.Estimate { return liveServerOutput(data, false) }

// liveServerOutput is estimateLiveServerOutput for a session whose video may be measured
// elsewhere. Parameters: data is validated provider JSON and measured leaves out video,
// which liveAvatarStream then accounts for. Returns: as there.
func liveServerOutput(data []byte, measured bool) realtime.Estimate {
	var event struct {
		Content *struct {
			Model *struct {
				Parts []struct {
					Text   string          `json:"text"`
					Inline *liveBlob       `json:"inlineData"`
					Code   json.RawMessage `json:"executableCode"`
					Result json.RawMessage `json:"codeExecutionResult"`
				} `json:"parts"`
			} `json:"modelTurn"`
			Output *struct {
				Text string `json:"text"`
			} `json:"outputTranscription"`
		} `json:"serverContent"`
		Tool json.RawMessage `json:"toolCall"`
	}
	if json.Unmarshal(data, &event) != nil {
		return realtime.Estimate{}
	}
	var total realtime.Estimate
	total.OutputText = int64(len(event.Tool))
	if event.Content == nil {
		return total
	}
	if event.Content.Output != nil {
		total.OutputText += int64(len(event.Content.Output.Text))
	}
	if event.Content.Model != nil {
		for _, part := range event.Content.Model.Parts {
			// The program is output, and its result is read again as input.
			total.OutputText += int64(len(part.Text) + len(part.Code) + len(part.Result))
			if part.Inline != nil {
				rate := int64(liveOutputSampleRate)
				kind, params, err := mime.ParseMediaType(part.Inline.mime())
				if measured && err == nil && strings.HasPrefix(kind, "video/") {
					continue
				}
				if err == nil {
					if value, err := strconv.ParseInt(params["rate"], 10, 64); err == nil && value > 0 {
						rate = value
					}
				}
				// Provider output media is always billed; price unknown kinds as audio.
				total.OutputAudio += pcmTokens(base64DecodedBound(part.Inline.Data), rate)
			}
		}
	}
	return total
}

// liveTurnOutputAllowance returns the per-turn output reserve. Parameters: setup
// is the validated setup frame. Returns: generationConfig.maxOutputTokens when
// the client set a positive provider-enforced cap, otherwise the default reserve.
func liveTurnOutputAllowance(setup []byte) int64 {
	var frame struct {
		Setup struct {
			Generation struct {
				MaxOutputTokens json.Number `json:"maxOutputTokens"`
			} `json:"generationConfig"`
		} `json:"setup"`
	}
	if json.Unmarshal(setup, &frame) != nil {
		return liveDefaultTurnOutputTokens
	}
	if value, err := frame.Setup.Generation.MaxOutputTokens.Int64(); err == nil && value > 0 {
		return value
	}
	// A fractional or exponent form still caps the provider; round it up so the
	// allowance never understates that cap.
	if value, err := frame.Setup.Generation.MaxOutputTokens.Float64(); err == nil && value > 0 && !math.IsInf(value, 0) {
		return int64(min(math.Ceil(value), float64(math.MaxInt32)))
	}
	return liveDefaultTurnOutputTokens
}
