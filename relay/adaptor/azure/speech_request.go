package azure

import (
	"encoding/json"
	"encoding/xml"
	"strings"
	"unicode"

	"github.com/Laisky/errors/v2"
)

// SpeechRequest describes the translated SSML wire data and the chosen audio format.
type SpeechRequest struct {
	SSML         []byte
	OutputFormat string
	MediaType    string
	Characters   int
}

var legacySpeechVoices = map[string]string{
	"alloy": "Alloy", "echo": "Echo", "fable": "Fable",
	"onyx": "Onyx", "nova": "Nova", "shimmer": "Shimmer",
}

var speechFormats = map[string]struct{ name, media string }{
	"mp3":  {"audio-24khz-48kbitrate-mono-mp3", "audio/mpeg"},
	"opus": {"ogg-24khz-16bit-mono-opus", "audio/ogg"},
	"wav":  {"riff-24khz-16bit-mono-pcm", "audio/wav"},
	"pcm":  {"raw-24khz-16bit-mono-pcm", "audio/pcm"},
}

// PrepareSpeech translates the standard JSON request and mapped model to one
// deterministic SSML request. Unsupported controls fail instead of being lost.
func PrepareSpeech(body []byte, mappedModel string) (SpeechRequest, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return SpeechRequest{}, errors.Wrap(err, "decode Azure Speech request")
	}
	for key := range fields {
		switch key {
		case "model", "input", "voice", "response_format", "speed", "instructions", "stream_format":
		default:
			return SpeechRequest{}, errors.New("Azure Speech does not support one or more request fields")
		}
	}
	var payload struct {
		Input        string   `json:"input"`
		Voice        string   `json:"voice"`
		Format       string   `json:"response_format"`
		Speed        *float64 `json:"speed"`
		Instructions string   `json:"instructions"`
		StreamFormat string   `json:"stream_format"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return SpeechRequest{}, errors.Wrap(err, "decode Azure Speech options")
	}
	if payload.Instructions != "" || payload.Speed != nil && *payload.Speed != 1 ||
		payload.StreamFormat != "" && payload.StreamFormat != "audio" {
		return SpeechRequest{}, errors.New("Azure Speech legacy OpenAI voices do not support instructions, non-default speed, or SSE")
	}
	voice, ok := legacySpeechVoices[payload.Voice]
	if !ok {
		return SpeechRequest{}, errors.New("Azure Speech migration supports alloy, echo, fable, onyx, nova and shimmer")
	}
	voice = "en-US-" + voice + "MultilingualNeural"
	switch mappedModel {
	case SpeechOpenAIVoices:
	case SpeechOpenAIHDVoices:
		voice += "HD"
	default:
		return SpeechRequest{}, errors.New("map the model to azure-speech-openai or azure-speech-openai-hd")
	}
	format := payload.Format
	if format == "" {
		format = "mp3"
	}
	wire, ok := speechFormats[format]
	if !ok {
		return SpeechRequest{}, errors.New("Azure Speech supports mp3, opus, wav and pcm output")
	}
	if strings.TrimSpace(payload.Input) == "" {
		return SpeechRequest{}, errors.New("Azure Speech input must not be empty")
	}
	characters := 0
	for _, r := range payload.Input {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0xfffe || r == 0xffff {
			return SpeechRequest{}, errors.New("Azure Speech input contains an invalid XML character")
		}
		characters++
		if unicode.Is(unicode.Han, r) {
			characters++
		}
	}
	// Microsoft excludes the speak and voice tags from its character count.
	// Encoding user text as XML chardata adds no user-controlled SSML markup.
	doc := struct {
		XMLName   xml.Name `xml:"speak"`
		Version   string   `xml:"version,attr"`
		Namespace string   `xml:"xmlns,attr"`
		Lang      string   `xml:"xml:lang,attr"`
		Voice     struct {
			Name string `xml:"name,attr"`
			Text string `xml:",chardata"`
		} `xml:"voice"`
	}{Version: "1.0", Namespace: "http://www.w3.org/2001/10/synthesis", Lang: "en-US"}
	doc.Voice.Name = voice
	doc.Voice.Text = payload.Input
	ssml, err := xml.Marshal(doc)
	if err != nil {
		return SpeechRequest{}, errors.Wrap(err, "encode Azure Speech SSML")
	}
	return SpeechRequest{SSML: ssml, OutputFormat: wire.name, MediaType: wire.media, Characters: characters}, nil
}
