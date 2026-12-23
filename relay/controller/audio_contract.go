package controller

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// normalizeAudioWire builds the provider body of one attempt: it writes the mapped model
// and resolves documented provider aliases, and keeps files, extension fields, explicit
// false and large integers unchanged. Parameters: c holds the client body, which stays as
// it is for a retry, mode is the relay mode, channel the channel type, actualModel the
// mapped model and tts the decoded speech request, whose response format may be completed.
// Returns: the body and its Content-Type, or an error for a request that the channel
// cannot serve.
func normalizeAudioWire(c *gin.Context, mode, channel int, actualModel string, tts *openai.TextToSpeechRequest) ([]byte, string, error) {
	body, err := common.GetRequestBody(c)
	if err != nil {
		return nil, "", errors.Wrap(err, "read audio request")
	}
	contentType := c.GetHeader("Content-Type")
	if mode != relaymode.AudioSpeech {
		return normalizeUploadBody(body, contentType, actualModel)
	}
	wire, err := normalizeSpeechBody(body, channel, actualModel, tts)
	return wire, contentType, err
}

// normalizeSpeechBody builds a JSON speech body. Parameters and returns are those of
// normalizeAudioWire.
func normalizeSpeechBody(body []byte, channel int, actualModel string, tts *openai.TextToSpeechRequest) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, errors.Wrap(err, "decode speech request")
	}
	if fields == nil {
		return nil, errors.New("speech body must be a JSON object")
	}
	// A case-folded spelling of extra_body gets the same protected-field
	// policy instead of reaching the provider verbatim.
	if err := canonicalizeExtraBodyKey(fields); err != nil {
		return nil, errors.Wrap(err, "normalize audio extra_body")
	}
	var extra map[string]json.RawMessage
	if err := decodeAudioField(fields, extraBodyKey, "audio extra_body", &extra); err != nil {
		return nil, err
	}
	for key, value := range extra {
		if key == "model" || key == "input" {
			return nil, errors.New("extra_body cannot override audio model or metered input")
		}
		if _, present := fields[key]; !present {
			fields[key] = value
		}
	}
	delete(fields, extraBodyKey)
	if err := setAudioField(fields, "model", actualModel); err != nil {
		return nil, err
	}
	if channel == channeltype.Mistral {
		if err := normalizeMistralSpeech(fields, tts); err != nil {
			return nil, err
		}
	}
	if channel == channeltype.Groq && strings.HasPrefix(actualModel, "canopylabs/orpheus-") {
		if utf8.RuneCountInString(tts.Input) > 200 {
			return nil, errors.New("Orpheus speech input exceeds 200 characters")
		}
		format := ""
		if err := decodeAudioField(fields, "response_format", "Orpheus response_format", &format); err != nil {
			return nil, err
		}
		if format != "" && format != "wav" {
			return nil, errors.New("Orpheus supports WAV output only")
		}
		fields["response_format"] = json.RawMessage(`"wav"`)
		tts.ResponseFormat = "wav"
	}
	wire, err := json.Marshal(fields)
	return wire, errors.Wrap(err, "encode normalized speech request")
}

// normalizeMistralSpeech translates the standard speech fields to those of Mistral.
// Parameters: fields is the request object, which is changed, and tts receives the
// response format. Returns: an error for a request that Mistral cannot serve.
func normalizeMistralSpeech(fields map[string]json.RawMessage, tts *openai.TextToSpeechRequest) error {
	stream := false
	if err := decodeAudioField(fields, "stream", "speech stream", &stream); err != nil {
		return err
	}
	if stream {
		return errors.New("Mistral standard audio/speech currently requires stream=false")
	}
	var voice, voiceID, reference string
	for key, target := range map[string]*string{"voice": &voice, "voice_id": &voiceID, "ref_audio": &reference} {
		if err := decodeAudioField(fields, key, key, target); err != nil {
			return err
		}
	}
	if voice != "" && voiceID != "" && voice != voiceID {
		return errors.New("voice and voice_id conflict")
	}
	voiceID = cmp.Or(voiceID, voice)
	if (voiceID == "") == (reference == "") {
		return errors.New("Mistral speech requires exactly one voice (voice_id) or ref_audio")
	}
	if voiceID != "" {
		if err := setAudioField(fields, "voice_id", voiceID); err != nil {
			return err
		}
	}
	delete(fields, "voice")
	if _, stated := fields["speed"]; stated {
		speed := 0.0 // also for null
		if err := decodeAudioField(fields, "speed", "speech speed", &speed); err != nil {
			return err
		}
		if speed != 1 {
			return errors.New("Mistral speech does not support the standard speed parameter")
		}
		delete(fields, "speed")
	}
	if err := decodeAudioField(fields, "response_format", "response_format", &tts.ResponseFormat); err != nil {
		return err
	}
	tts.ResponseFormat = cmp.Or(tts.ResponseFormat, "mp3")
	switch tts.ResponseFormat {
	case "mp3", "wav", "flac", "opus":
		return setAudioField(fields, "response_format", tts.ResponseFormat)
	default:
		return errors.New("Mistral standard speech supports mp3, wav, flac, or opus; native float32 PCM is not standard PCM16")
	}
}

// decodeAudioField decodes one field of a speech request into target. Parameters: fields is
// the request object, key the field and label its name in an error. Returns: an error for a
// value of another type; an absent field leaves target unchanged.
func decodeAudioField(fields map[string]json.RawMessage, key, label string, target any) error {
	raw, ok := fields[key]
	if !ok {
		return nil
	}
	return errors.Wrapf(json.Unmarshal(raw, target), "decode %s", label)
}

// setAudioField writes a string field of a speech request. Parameters: fields is the request
// object, key the field and value its text. Returns: an encoding error.
func setAudioField(fields map[string]json.RawMessage, key, value string) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return errors.Wrapf(err, "encode %s", key)
	}
	fields[key] = encoded
	return nil
}

// normalizeUploadBody copies a multipart upload with the mapped model. Parameters: body and
// contentType are the client's and actualModel is the mapped model. Returns: the body and
// its Content-Type, or an error for anything but one file with at most one model.
func normalizeUploadBody(body []byte, contentType, actualModel string) ([]byte, string, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, "", errors.Wrap(err, "decode audio Content-Type")
	}
	if mediaType != "multipart/form-data" || params["boundary"] == "" {
		return nil, "", errors.New("standard transcription requires a multipart file upload")
	}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var out bytes.Buffer
	writer := multipart.NewWriter(&out)
	models, files := 0, 0
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", errors.Wrap(err, "read audio form part")
		}
		switch part.FormName() {
		case "url", "file_url", "audio_url":
			return nil, "", errors.New("a metered file upload cannot also select a remote audio URL")
		case "model":
			if models++; models > 1 {
				return nil, "", errors.New("audio request contains duplicate model fields")
			}
			continue
		case "file":
			files++
		}
		target, err := writer.CreatePart(part.Header)
		if err != nil {
			return nil, "", errors.Wrap(err, "write audio form part")
		}
		if _, err := io.Copy(target, part); err != nil {
			return nil, "", errors.Wrap(err, "copy audio form part")
		}
	}
	if files != 1 {
		return nil, "", errors.New("audio request requires exactly one file")
	}
	if err := writer.WriteField("model", actualModel); err != nil {
		return nil, "", errors.Wrap(err, "write mapped audio model")
	}
	if err := writer.Close(); err != nil {
		return nil, "", errors.Wrap(err, "close audio multipart body")
	}
	return out.Bytes(), writer.FormDataContentType(), nil
}

// decimalProduct multiplies quantities exactly, each taken as the decimal it prints as.
// Parameters: values are the factors. Returns: the product, and false for a value that is
// negative or not finite.
func decimalProduct(values ...float64) (*big.Rat, bool) {
	product := big.NewRat(1, 1)
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return nil, false
		}
		factor, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'f', -1, 64))
		if !ok {
			return nil, false
		}
		product.Mul(product, factor)
	}
	return product, true
}

// ceilQuota rounds an exact charge up to whole quota. Parameter amount is not negative.
// Returns: the quota, and false when it exceeds int64.
func ceilQuota(amount *big.Rat) (int64, bool) {
	quota, remainder := new(big.Int).QuoRem(amount.Num(), amount.Denom(), new(big.Int))
	if remainder.Sign() != 0 {
		quota.Add(quota, big.NewInt(1))
	}
	return quota.Int64(), quota.IsInt64()
}

// decimalQuotaProduct multiplies nonnegative finite quantities as decimals and rounds up
// once, so that neither floating-point noise nor an overflow changes a charge. Parameters:
// values are the factors. Returns: the quota, or an error for an invalid or too large value.
func decimalQuotaProduct(values ...float64) (int64, error) {
	return decimalQuotaRate(1, values...)
}

// decimalQuotaRate is decimalQuotaProduct divided by a positive unit denomination before
// the rounding, so that an hour or minute tariff never becomes a repeating price per
// second. Parameters: denominator is the unit and values are the factors. Returns: the
// quota, or an error for an invalid or too large value.
func decimalQuotaRate(denominator float64, values ...float64) (int64, error) {
	unit, ok := decimalProduct(denominator)
	if !ok || denominator == 0 {
		return 0, errors.New("billing rate denominator must be finite and positive")
	}
	cost, ok := decimalProduct(values...)
	if !ok {
		return 0, errors.New("billing quantities must be finite and nonnegative")
	}
	quota, ok := ceilQuota(cost.Quo(cost, unit))
	if !ok {
		return 0, errors.New("audio charge exceeds supported quota range")
	}
	return quota, nil
}

// quoteAudioInput returns the final input-based charge and diagnostic unit label.
// Direct tariffs override tokenizer approximations. A ratio-only administrator
// override retains its historic unit rate instead of silently using provider USD.
func quoteAudioInput(mode int, text string, seconds, tokensPerSecond, modelRatio, group float64, cfg *adaptor.AudioPricingConfig, ratioOverride bool) (int64, string, error) {
	if mode == relaymode.AudioSpeech {
		quantity := utf8.RuneCountInString(text)
		unit := "characters"
		if cfg != nil && cfg.InputUnit == "utf8_bytes" {
			quantity = len(text)
			unit = "utf8_bytes"
		}
		if quantity == 0 {
			return 0, unit, errors.New("speech input is empty")
		}
		if cfg != nil && (cfg.InputUnit == "characters" || cfg.InputUnit == "utf8_bytes") && !ratioOverride {
			quota, err := decimalQuotaRate(cfg.InputPriceQuantity, float64(quantity), cfg.InputPriceUsd, float64(billingratio.QuotaPerUsd), group)
			return quota, unit, err
		}
		if ratioOverride {
			unit += " (operator ratio per unit)"
		} else {
			unit += " (configured legacy unit ratio)"
		}
		quota, err := decimalQuotaProduct(float64(quantity), modelRatio, group)
		return quota, unit, err
	}
	return quoteAudioSeconds(seconds, tokensPerSecond, modelRatio, group, cfg, ratioOverride)
}

// quoteAudioSeconds prices a duration, of an uploaded recording or of generated
// speech. Parameters: seconds is the duration, tokensPerSecond and modelRatio convert
// it when cfg has no duration price, group is the final multiplier, and ratioOverride
// marks an operator's flat ratio, which replaces the prices of cfg. Returns: the quota
// rounded up once, the billing unit, or an error for an invalid duration or tariff.
func quoteAudioSeconds(seconds, tokensPerSecond, modelRatio, group float64, cfg *adaptor.AudioPricingConfig, ratioOverride bool) (int64, string, error) {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return 0, "seconds", errors.New("audio duration must be finite and positive")
	}
	if cfg != nil {
		if math.IsNaN(cfg.MinimumBillableSeconds) || math.IsInf(cfg.MinimumBillableSeconds, 0) || cfg.MinimumBillableSeconds < 0 || math.IsNaN(cfg.BillingIncrementSeconds) || math.IsInf(cfg.BillingIncrementSeconds, 0) || cfg.BillingIncrementSeconds < 0 {
			return 0, "seconds", errors.New("invalid audio billing minimum or increment")
		}
		seconds = max(seconds, cfg.MinimumBillableSeconds)
		if cfg.BillingIncrementSeconds > 0 {
			count, err := decimalQuotaRate(cfg.BillingIncrementSeconds, seconds)
			if err != nil {
				return 0, "seconds", err
			}
			// Reconstruct the rounded duration as a decimal, not count*increment.
			step, _ := decimalProduct(cfg.BillingIncrementSeconds)
			seconds, _ = step.Mul(step, new(big.Rat).SetInt64(count)).Float64()
		}
		if cfg.InputUnit == "seconds" && !ratioOverride {
			quota, err := decimalQuotaRate(cfg.InputPriceQuantity, seconds, cfg.InputPriceUsd, float64(billingratio.QuotaPerUsd), group)
			return quota, "seconds", err
		}
		if cfg.UsdPerSecond > 0 && !ratioOverride {
			quota, err := decimalQuotaProduct(seconds, cfg.UsdPerSecond, float64(billingratio.QuotaPerUsd), group)
			return quota, "seconds", err
		}
	}
	quota, err := decimalQuotaProduct(seconds, tokensPerSecond, modelRatio, group)
	if ratioOverride {
		return quota, fmt.Sprintf("seconds at %g tokens per second (operator ratio per token)", tokensPerSecond), err
	}
	return quota, "seconds (configured token conversion)", err
}

// normalizeAudioResponse detects JSON error envelopes and converts Mistral's
// base64 receipt into the standard binary speech response. It never changes
// arbitrary provider binary payloads or attaches credentials to generated media.
func normalizeAudioResponse(resp *http.Response, mode, channel int, format string) error {
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	mistralSpeech := channel == channeltype.Mistral && mode == relaymode.AudioSpeech
	if !mistralSpeech && !strings.Contains(contentType, "json") {
		if strings.Contains(contentType, "text/html") {
			return errors.New("unexpected HTML audio response")
		}
		if mode == relaymode.AudioSpeech {
			reader := bufio.NewReader(resp.Body)
			if _, err := reader.Peek(1); err != nil {
				return errors.Wrap(err, "empty or unreadable speech audio")
			}
			resp.Body = &audioReadCloser{Reader: reader, Closer: resp.Body}
		}
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (64<<20)+1))
	if err != nil {
		return errors.Wrap(err, "read audio response")
	}
	if len(body) > 64<<20 {
		return errors.New("audio response exceeds 64 MiB")
	}
	if err := resp.Body.Close(); err != nil {
		return errors.Wrap(err, "close audio response")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return errors.Wrap(err, "decode audio JSON response")
	}
	if raw, ok := payload["error"]; ok && string(raw) != "null" {
		return errors.New("upstream returned an audio error envelope")
	}
	if !mistralSpeech {
		if mode == relaymode.AudioSpeech {
			return errors.New("binary speech endpoint returned JSON instead of audio")
		}
		var text string
		raw, exists := payload["text"]
		if !exists || string(raw) == "null" {
			return errors.New("transcription response is missing text")
		}
		if err := json.Unmarshal(raw, &text); err != nil {
			return errors.Wrap(err, "decode transcription text")
		}
		return nil
	}
	var audio string
	if err := json.Unmarshal(payload["audio_data"], &audio); err != nil {
		return errors.Wrap(err, "decode Mistral audio_data")
	}
	decoded, err := base64.StdEncoding.DecodeString(audio)
	if err != nil {
		return errors.Wrap(err, "decode Mistral speech audio")
	}
	if len(decoded) == 0 {
		return errors.New("Mistral returned empty speech audio")
	}
	mimeType := map[string]string{"mp3": "audio/mpeg", "wav": "audio/wav", "flac": "audio/flac", "opus": "audio/ogg"}[format]
	if mimeType == "" {
		return errors.New("unsupported Mistral speech format")
	}
	resp.Body = io.NopCloser(bytes.NewReader(decoded))
	resp.ContentLength = int64(len(decoded))
	resp.Header.Set("Content-Type", mimeType)
	resp.Header.Set("Content-Length", strconv.Itoa(len(decoded)))
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("ETag")
	return nil
}

// audioReadCloser retains the upstream closer when peeking into binary speech.
// Its Reader preserves every byte, while Closer releases the actual connection.
type audioReadCloser struct {
	io.Reader
	io.Closer
}
