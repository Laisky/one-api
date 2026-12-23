package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// audioMeterMaxText bounds the JSON or text of a response that is kept to read
	// its receipt; normalizeAudioResponse refuses longer JSON.
	audioMeterMaxText = 64 << 20
	// audioMeterMaxSpeech bounds the speech that is kept to measure its duration.
	// The rest of a longer response is measured by its size.
	audioMeterMaxSpeech = 32 << 20
	// audioMeterMaxEvent bounds one server-sent event line.
	audioMeterMaxEvent = 8 << 20
	// speechPCMBytesPerSecond is the data rate of the pcm response format: 16-bit
	// mono samples at 24 kHz
	// (https://developers.openai.com/api/docs/guides/text-to-speech).
	speechPCMBytesPerSecond = 24000 * 2
)

// audioReceipt is what one audio response states and measures.
type audioReceipt struct {
	// usage holds the reported tokens, nil without a token receipt.
	usage *relaymodel.Usage
	// incomplete reports that the counts of usage do not add up.
	incomplete bool
	// seconds is the reported duration of the uploaded recording.
	seconds float64
	// transcript is the recognized text, kept only when its tokens must be counted.
	transcript string
	// speechSeconds is the measured duration of the generated speech, and complete
	// tells that the whole response was received.
	speechSeconds float64
	complete      bool
}

// reported returns the token counts to settle. It takes no parameters. Returns: a
// copy of the reported usage, empty without one, and the label of missing counts.
func (r audioReceipt) reported() (relaymodel.Usage, string) {
	switch {
	case r.usage == nil:
		return relaymodel.Usage{}, audioUsageMissingReason
	case r.incomplete:
		return *r.usage, audioUsageIncompleteReason
	default:
		return *r.usage, ""
	}
}

// audioWireUsage is the usage object of the audio endpoints: token counts, or the
// billed seconds of the recording. Sources:
// https://developers.openai.com/api/reference/resources/audio/subresources/transcriptions/methods/create
// https://developers.openai.com/api/reference/resources/audio/subresources/speech/methods/create
// https://docs.mistral.ai/api/endpoint/audio/transcriptions (prompt_audio_seconds)
type audioWireUsage struct {
	Type               string                  `json:"type"`
	Seconds            float64                 `json:"seconds"`
	PromptAudioSeconds relaymodel.AudioSeconds `json:"prompt_audio_seconds"`
	InputTokens        int                     `json:"input_tokens"`
	OutputTokens       int                     `json:"output_tokens"`
	TotalTokens        int                     `json:"total_tokens"`
	InputTokenDetails  *struct {
		TextTokens  int `json:"text_tokens"`
		AudioTokens int `json:"audio_tokens"`
	} `json:"input_token_details"`
}

// audioEnvelope is the part of a response, or of one of its events, that a receipt
// needs.
type audioEnvelope struct {
	Type  string          `json:"type"`
	Usage *audioWireUsage `json:"usage"`
	Text  string          `json:"text"`
	Delta string          `json:"delta"`
	Audio string          `json:"audio"`
}

// audioResponseMeter observes an audio response while it is copied to the client.
type audioResponseMeter struct {
	mode           int
	events, speech bool
	format         string
	// keepSpeech and keepText keep what a token estimate would need.
	keepSpeech, keepText bool

	kept     bytes.Buffer
	size     int64
	line     bytes.Buffer
	skipLine bool
	result   audioReceipt
}

// newAudioResponseMeter prepares the observation of one response. Parameters: plan
// is the priced request, contentType the media type of the response and format the
// requested speech format. Returns: the meter, which is an io.Writer.
func newAudioResponseMeter(plan audioPlan, contentType, format string) *audioResponseMeter {
	contentType = strings.ToLower(contentType)
	meter := &audioResponseMeter{mode: plan.mode, format: strings.ToLower(strings.TrimSpace(format)), events: strings.Contains(contentType, "text/event-stream")}
	estimates := plan.outputTokensPerSecond > 0
	json := strings.Contains(contentType, "json")
	meter.speech = plan.mode == relaymode.AudioSpeech && !json
	meter.keepSpeech = meter.speech && (estimates || plan.speechBySecond())
	meter.keepText = json || (plan.mode != relaymode.AudioSpeech && estimates)
	return meter
}

// Write observes the next bytes of the response. Parameter data is a chunk. It
// never fails, so metering cannot interrupt the response.
func (m *audioResponseMeter) Write(data []byte) (int, error) {
	switch {
	case m.events:
		m.scanEvents(data)
	case m.speech:
		m.addSpeech(data)
	case m.keepText && m.kept.Len() < audioMeterMaxText:
		m.kept.Write(data[:min(len(data), audioMeterMaxText-m.kept.Len())])
	}
	return len(data), nil
}

// addSpeech counts generated audio and keeps its beginning when a duration may have
// to be measured. Parameter data is decoded audio.
func (m *audioResponseMeter) addSpeech(data []byte) {
	m.size += int64(len(data))
	if m.keepSpeech && m.kept.Len() < audioMeterMaxSpeech {
		m.kept.Write(data[:min(len(data), audioMeterMaxSpeech-m.kept.Len())])
	}
}

// scanEvents splits server-sent events into lines. Parameter data is the next chunk.
// A line beyond the bound is skipped, so a response cannot exhaust memory.
func (m *audioResponseMeter) scanEvents(data []byte) {
	for len(data) > 0 {
		part, rest, ended := bytes.Cut(data, []byte("\n"))
		data = rest
		if m.line.Len()+len(part) > audioMeterMaxEvent {
			m.skipLine = true
			m.line.Reset()
		}
		if !m.skipLine {
			m.line.Write(part)
		}
		if ended {
			m.endLine()
		}
	}
}

// endLine reads the finished event line. It takes no parameters.
func (m *audioResponseMeter) endLine() {
	line := bytes.TrimSpace(m.line.Bytes())
	payload, isData := bytes.CutPrefix(line, []byte("data:"))
	if isData && !m.skipLine {
		var event audioEnvelope
		if err := json.Unmarshal(payload, &event); err == nil {
			m.readEvent(event)
		}
	}
	m.line.Reset()
	m.skipLine = false
}

// readEvent takes the receipt and the metered content of one event. Parameter event
// is speech.audio.* or transcript.text.*.
func (m *audioResponseMeter) readEvent(event audioEnvelope) {
	if event.Usage != nil {
		m.readUsage(*event.Usage)
	}
	if m.keepSpeech && event.Audio != "" {
		if audio, err := base64.StdEncoding.DecodeString(event.Audio); err == nil {
			m.addSpeech(audio)
		}
	}
	if m.keepText {
		if event.Text != "" { // transcript.text.done repeats the whole text
			m.kept.Reset()
			m.kept.WriteString(event.Text)
		} else if m.kept.Len()+len(event.Delta) <= audioMeterMaxEvent {
			m.kept.WriteString(event.Delta)
		}
	}
}

// readUsage takes the last usage object of the response. Parameter wire is the
// provider's object. Negative counts state nothing. Tokens of the total that neither
// side claims are taken as output, the dearer side of every audio model.
func (m *audioResponseMeter) readUsage(wire audioWireUsage) {
	if wire.PromptAudioSeconds > 0 {
		m.result.seconds = float64(wire.PromptAudioSeconds)
		return
	}
	if wire.Type == "duration" || (wire.Type == "" && wire.Seconds > 0) {
		m.result.seconds = max(wire.Seconds, 0)
		return
	}
	if wire.InputTokens < 0 || wire.OutputTokens < 0 || wire.TotalTokens < 0 || wire.InputTokens+wire.OutputTokens+wire.TotalTokens == 0 {
		return
	}
	unclaimed := max(wire.TotalTokens-wire.InputTokens-wire.OutputTokens, 0)
	usage := &relaymodel.Usage{PromptTokens: wire.InputTokens, CompletionTokens: wire.OutputTokens + unclaimed}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if details := wire.InputTokenDetails; details != nil && details.TextTokens >= 0 && details.AudioTokens >= 0 {
		usage.PromptTokensDetails = &relaymodel.UsagePromptTokensDetails{TextTokens: details.TextTokens, AudioTokens: details.AudioTokens}
	}
	// A silent recording has a total but no output tokens.
	m.result.incomplete = unclaimed > 0 || usage.PromptTokens == 0 || (usage.CompletionTokens == 0 && wire.TotalTokens == 0)
	m.result.usage = usage
}

// receipt finishes the observation. Parameters: ctx bounds the media probe and plan
// tells what an estimate needs. Returns: the reported counts and the measurements
// that replace missing ones.
func (m *audioResponseMeter) receipt(ctx context.Context, plan audioPlan) audioReceipt {
	if m.events && m.line.Len() > 0 {
		m.endLine()
	}
	if !m.events && !m.speech && m.kept.Len() > 0 {
		var envelope audioEnvelope
		if err := json.Unmarshal(m.kept.Bytes(), &envelope); err == nil {
			if envelope.Usage != nil {
				m.readUsage(*envelope.Usage)
			}
			m.result.transcript = envelope.Text
		} else {
			m.result.transcript = subtitleText(m.kept.Bytes())
		}
	}
	if m.events && m.keepText {
		m.result.transcript = m.kept.String()
	}
	if m.keepSpeech && (m.result.usage == nil || plan.speechBySecond()) {
		m.result.speechSeconds = m.speechDuration(ctx)
	}
	return m.result
}

// speechDuration measures the generated speech. Parameter ctx bounds the media
// probe. Returns: seconds, or zero when the audio cannot be measured. Streamed WAV
// files carry a placeholder length, so WAV and PCM are measured by their data rate.
func (m *audioResponseMeter) speechDuration(ctx context.Context) float64 {
	if m.size == 0 {
		return 0
	}
	if rate, ok := openai.WAVBytesPerSecond(m.kept.Bytes()); ok {
		return float64(m.size) / rate
	}
	if m.format == "pcm" {
		return float64(m.size) / speechPCMBytesPerSecond
	}
	seconds, err := helper.GetAudioTokens(ctx, bytes.NewReader(m.kept.Bytes()), 1)
	if err != nil {
		gmw.GetLogger(ctx).Debug("generated speech cannot be measured; its charge is estimated from the text",
			zap.Int64("bytes", m.size), zap.Error(err))
		return 0
	}
	return seconds * float64(m.size) / float64(m.kept.Len())
}

// subtitleText returns the spoken text of a transcript: the first line after each
// timestamp of an srt or vtt file, or the whole of a plain text. Parameter body is the
// response.
func subtitleText(body []byte) string {
	if !bytes.Contains(body, []byte("-->")) {
		return strings.TrimSuffix(string(body), "\n")
	}
	var spoken strings.Builder
	afterTimestamp := false
	for line := range strings.SplitSeq(string(body), "\n") {
		if afterTimestamp {
			spoken.WriteString(strings.TrimSuffix(line, "\r"))
		}
		afterTimestamp = !afterTimestamp && strings.Contains(line, "-->")
	}
	return spoken.String()
}

// relayAudioBody copies a response to the client and to its meter. Parameters: writer
// is the client, body the provider's response and meter the observer. Returns: the
// first failure. After a failed client write a response whose receipt or duration is
// still outstanding is read to its end, because the provider bills all of it.
func relayAudioBody(writer gin.ResponseWriter, body io.Reader, meter *audioResponseMeter) error {
	chunk := make([]byte, 32<<10)
	var writeErr error
	for {
		size, readErr := body.Read(chunk)
		if size > 0 {
			_, _ = meter.Write(chunk[:size])
			if writeErr == nil {
				if _, err := writer.Write(chunk[:size]); err != nil {
					writeErr = errors.Wrap(err, "write audio response")
				} else if meter.events {
					writer.Flush()
				}
			}
			if writeErr != nil && !meter.events && !meter.keepSpeech {
				return writeErr
			}
		}
		if errors.Is(readErr, io.EOF) {
			meter.result.complete = true
			return writeErr
		}
		if readErr != nil {
			if writeErr != nil {
				return writeErr
			}
			return errors.Wrap(readErr, "read audio response")
		}
	}
}
