// Package tts converts standard speech requests and Gemini GenerateContent audio receipts.
package tts

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"
)

const (
	MaxInputTokens  = 8192
	MaxOutputTokens = 16384
	MaxAudioBytes   = 32 << 20
	maxWireBytes    = 64 << 20
	sampleRate      = 24000
	// TokensPerSecond is the published size of speech in audio tokens
	// (https://ai.google.dev/gemini-api/docs/pricing), and pcmBytesPerToken the 16-bit
	// mono PCM of one of them.
	TokensPerSecond  = 25
	pcmBytesPerToken = 2 * sampleRate / TokensPerSecond
)

// Plan holds one validated request. It never stores credentials in diagnostic fields.
type Plan struct {
	Body   []byte
	Format string
	// Stream tells that the client gets the audio in pieces, and UpstreamStream that
	// the provider sends it so.
	Stream         bool
	UpstreamStream bool
	SSE            bool
	Speed          float64
	OutputLimit    int
	Encoder        string
	// Prompt is the text that the provider counts as input.
	Prompt string
}

// Turn is a verbatim transcript segment with separate delivery metadata.
type Turn struct {
	Text    string `json:"text"`
	Speaker string `json:"speaker"`
	Style   string `json:"style,omitempty"`
}

// Speaker assigns a prebuilt Gemini voice to a named dialogue participant.
type Speaker struct {
	Speaker string `json:"speaker"`
	Voice   string `json:"voice"`
}

// extension exposes bounded multi-speaker turns without permitting arbitrary native payload overrides.
type extension struct {
	Speakers        []Speaker `json:"speakers,omitempty"`
	Turns           []Turn    `json:"turns,omitempty"`
	MaxOutputTokens int       `json:"max_output_tokens,omitempty"`
	LanguageCode    string    `json:"language_code,omitempty"`
}

// speechRequest is the accepted standard speech surface after extra_body normalization.
type speechRequest struct {
	Model          string    `json:"model"`
	Input          string    `json:"input"`
	Voice          string    `json:"voice"`
	Instructions   string    `json:"instructions,omitempty"`
	ResponseFormat string    `json:"response_format,omitempty"`
	StreamFormat   string    `json:"stream_format,omitempty"`
	Stream         bool      `json:"stream,omitempty"`
	Speed          *float64  `json:"speed,omitempty"`
	Gemini         extension `json:"gemini,omitempty"`
}

// strictJSON decodes exactly one JSON value, rejecting unknown fields and trailing data.
func strictJSON(data []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return errors.New("invalid speech JSON or unsupported field")
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("speech request contains trailing JSON")
	}
	return nil
}

// Prepare validates normalized client bytes and builds a native payload for actualModel
// on provider. Unknown options, unmetered transcripts, and unavailable codecs fail
// before dispatch.
func Prepare(body []byte, actualModel string, provider Provider) (*Plan, error) {
	speech, ok := findModel(actualModel)
	if !ok {
		return nil, errors.New("Gemini speech requires one of " + strings.Join(ModelIDs(), ", ") + "; other models, such as Live ones, use different protocols")
	}
	if len(body) > 128<<10 || !utf8.Valid(body) {
		return nil, errors.New("speech request exceeds 128 KiB or is not valid UTF-8")
	}
	var req speechRequest
	if err := strictJSON(body, &req); err != nil {
		return nil, err
	}
	if req.Model != actualModel {
		return nil, errors.New("speech model mapping mismatch")
	}
	if strings.TrimSpace(req.Input) == "" || utf8.RuneCountInString(req.Input) > 4096 {
		return nil, errors.New("speech input must contain 1 to 4096 valid UTF-8 characters")
	}
	if utf8.RuneCountInString(req.Instructions) > 4096 {
		return nil, errors.New("speech instructions exceed 4096 characters")
	}
	plan, err := newPlan(req)
	if err != nil {
		return nil, err
	}
	plan.UpstreamStream = plan.Stream && (provider == VertexAI || !speech.unaryOnGeminiAPI)
	if plan.OutputLimit, err = outputLimit(req.Gemini.MaxOutputTokens, provider); err != nil {
		return nil, err
	}
	parts, speechConfig, err := buildParts(req, speech)
	if err != nil {
		return nil, err
	}
	plan.Prompt = promptText(parts)
	if req.Gemini.LanguageCode != "" {
		speechConfig["languageCode"] = req.Gemini.LanguageCode
	}
	if plan.Body, err = plan.nativeBody(parts, speechConfig, speech, provider); err != nil {
		return nil, err
	}
	if plan.Speed != 1 || (plan.Format != "pcm" && plan.Format != "wav") {
		plan.Encoder, err = exec.LookPath("ffmpeg")
		if err != nil {
			return nil, errors.New("ffmpeg is required for this speech format or speed; use pcm or wav at speed 1")
		}
	}
	return plan, nil
}

// newPlan validates how the client wants the audio. Parameter req is its request. Returns:
// a plan with the format, the streaming and the speed, or an error naming a bad option.
func newPlan(req speechRequest) (*Plan, error) {
	sse := req.StreamFormat == "sse"
	plan := &Plan{Format: cmp.Or(req.ResponseFormat, "mp3"), Stream: req.Stream || sse, SSE: sse, Speed: 1}
	if _, ok := speechFormats[plan.Format]; !ok {
		return nil, errors.New("unsupported speech response_format")
	}
	if !sse && req.StreamFormat != "" && req.StreamFormat != "audio" {
		return nil, errors.New("speech stream_format must be audio or sse")
	}
	if req.Speed != nil {
		plan.Speed = *req.Speed
	}
	if plan.Speed < 0.25 || plan.Speed > 4 {
		return nil, errors.New("speech speed must be between 0.25 and 4")
	}
	return plan, nil
}

// nativeBody encodes the GenerateContent request of a plan. Parameters: parts and
// speechConfig come from buildParts, and speech and provider tell which fields the
// endpoint takes. Returns: the JSON body.
func (p *Plan) nativeBody(parts []speechPart, speechConfig map[string]any, speech speechModel, provider Provider) ([]byte, error) {
	generation := map[string]any{"responseModalities": []string{"AUDIO"}, "speechConfig": speechConfig}
	if provider != VertexAI {
		// Vertex AI answers 400 to every value of this field.
		generation["maxOutputTokens"] = p.OutputLimit
	}
	if speech.speechMetadata {
		// Older models always return headerless 16-bit PCM at 24 kHz.
		generation["responseFormat"] = map[string]any{"audio": map[string]any{"mimeType": "AUDIO_L16", "sampleRate": sampleRate}}
	}
	body, err := json.Marshal(map[string]any{
		"contents":         []any{map[string]any{"role": "user", "parts": parts}},
		"generationConfig": generation,
	})
	return body, errors.Wrap(err, "encode native speech request")
}

// speechPart is a piece of the transcript, and speechMetadata who speaks it and how.
type speechPart struct {
	Metadata speechMetadata `json:"speech_metadata,omitzero"`
	Text     string         `json:"text"`
}

// speechMetadata is a field of its own, which the model does not read out.
type speechMetadata struct {
	Speaker string `json:"speaker,omitempty"`
	Style   string `json:"style"`
}

// promptText returns the text of a request that the provider counts as input: the
// transcript, the speakers and the styles. Parameter parts is the result of
// buildParts.
func promptText(parts []speechPart) string {
	var text strings.Builder
	for _, part := range parts {
		text.WriteString(part.Text + "\n" + part.Metadata.Speaker + "\n" + part.Metadata.Style + "\n")
	}
	return strings.TrimSpace(text.String())
}

// buildParts builds the text parts and the speechConfig of a request, validating that
// dialogue cannot replace metered input. Parameters: req is the client request and
// speech its model.
func buildParts(req speechRequest, speech speechModel) ([]speechPart, map[string]any, error) {
	if len(req.Gemini.LanguageCode) > 35 {
		return nil, nil, errors.New("invalid Gemini speech language code")
	}
	if len(req.Gemini.Speakers) == 0 && len(req.Gemini.Turns) == 0 {
		if strings.TrimSpace(req.Voice) == "" || len(req.Voice) > 8192 {
			return nil, nil, errors.New("a Gemini voice string is required")
		}
		if !speech.speechMetadata {
			if !prebuiltVoice(req.Voice) {
				return nil, nil, errors.New("this Gemini speech model takes only the name of a prebuilt voice")
			}
			return []speechPart{{Text: withStyle(req.Instructions, req.Input)}},
				map[string]any{"voiceConfig": prebuiltVoiceConfig(req.Voice)}, nil
		}
		return []speechPart{{Text: req.Input, Metadata: speechMetadata{Style: req.Instructions}}},
			map[string]any{"voiceConfig": map[string]string{"voice": req.Voice}}, nil
	}
	return buildDialogue(req, speech)
}

// buildDialogue is buildParts for a request with speakers and turns.
func buildDialogue(req speechRequest, speech speechModel) ([]speechPart, map[string]any, error) {
	if speech.singleSpeaker {
		return nil, nil, errors.New("this Gemini speech model has no dialogue")
	}
	if req.Voice != "" || len(req.Gemini.Speakers) != 2 || len(req.Gemini.Turns) < 2 || len(req.Gemini.Turns) > 128 {
		return nil, nil, errors.New("dialogue requires exactly two speakers and 2 to 128 turns, without a top-level voice")
	}
	known := make(map[string]bool, 2)
	voices := make([]any, 0, 2)
	for _, speaker := range req.Gemini.Speakers {
		if strings.TrimSpace(speaker.Speaker) == "" || len(speaker.Speaker) > 128 || known[speaker.Speaker] || !prebuiltVoice(speaker.Voice) {
			return nil, nil, errors.New("dialogue speakers must have unique names and prebuilt Gemini voices")
		}
		known[speaker.Speaker] = true
		voices = append(voices, map[string]any{"speaker": speaker.Speaker, "voiceConfig": prebuiltVoiceConfig(speaker.Voice)})
	}
	parts := make([]speechPart, 0, len(req.Gemini.Turns))
	var transcript, dialogue strings.Builder
	styleChars := 0
	for _, turn := range req.Gemini.Turns {
		if !known[turn.Speaker] || turn.Text == "" {
			return nil, nil, errors.New("every dialogue turn needs text and a configured speaker")
		}
		if turn.Style != "" && !speech.speechMetadata {
			return nil, nil, errors.New("this Gemini speech model takes one style for the whole dialogue; use instructions")
		}
		transcript.WriteString(turn.Text)
		dialogue.WriteString("\n" + turn.Speaker + ": " + turn.Text)
		style := cmp.Or(req.Instructions, turn.Style)
		if req.Instructions != "" && turn.Style != "" {
			style += "\n" + turn.Style
		}
		styleChars += utf8.RuneCountInString(style)
		if styleChars > 4096 || transcript.Len() > len(req.Input) {
			return nil, nil, errors.New("dialogue transcript or style exceeds its limit")
		}
		parts = append(parts, speechPart{Text: turn.Text, Metadata: speechMetadata{Speaker: turn.Speaker, Style: style}})
	}
	if transcript.String() != req.Input {
		return nil, nil, errors.New("dialogue turn text concatenation must exactly equal speech input")
	}
	config := map[string]any{"multiSpeakerVoiceConfig": map[string]any{"speakerVoiceConfigs": voices}}
	if speech.speechMetadata {
		return parts, config, nil
	}
	// Google's form of a dialogue for the older models names the speakers first.
	style := cmp.Or(req.Instructions, "TTS the following conversation between "+req.Gemini.Speakers[0].Speaker+" and "+req.Gemini.Speakers[1].Speaker)
	return []speechPart{{Text: strings.TrimSuffix(style, ":") + ":" + dialogue.String()}}, config, nil
}

// withStyle joins the style and the transcript in the form that Google documents for
// models without a field for the style. Parameters: style may be empty and text is the
// transcript. Returns: the text to send.
func withStyle(style, text string) string {
	if style == "" {
		return text
	}
	return strings.TrimSuffix(style, ":") + ": " + text
}

// prebuiltVoiceConfig returns the voiceConfig that selects one of Google's prebuilt
// voices. Parameter voice is its name.
func prebuiltVoiceConfig(voice string) map[string]any {
	return map[string]any{"prebuiltVoiceConfig": map[string]string{"voiceName": voice}}
}

// prebuiltVoice restricts multi-speaker synthesis to Google's documented prebuilt voice set.
func prebuiltVoice(voice string) bool {
	switch voice {
	case "Zephyr", "Puck", "Charon", "Kore", "Fenrir", "Leda", "Orus", "Aoede", "Callirrhoe", "Autonoe", "Enceladus", "Iapetus", "Umbriel", "Algieba", "Despina", "Erinome", "Algenib", "Rasalgethi", "Laomedeia", "Achernar", "Alnilam", "Schedar", "Gacrux", "Pulcherrima", "Achird", "Zubenelgenubi", "Vindemiatrix", "Sadachbia", "Sadaltager", "Sulafat":
		return true
	default:
		return false
	}
}
