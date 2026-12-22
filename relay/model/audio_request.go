package model

import "strings"

// audioModality is the modality name of spoken output in a Chat request.
const audioModality = "audio"

// RequestAudio is server-only evidence of the audio one request exchanges with a
// model. Settlement uses it only for receipt tokens the provider did not attribute
// to a modality: they can be audio tokens when the request carried or asked for
// audio.
type RequestAudio struct {
	// Input reports that the prompt carries a recording, and InputTokens is the
	// gateway's estimate of its tokens, zero while it is unknown.
	Input       bool
	InputTokens int
	// InputSeconds is the measured duration of the recordings, for a tariff that sells
	// them by the second, and DurationUnknown reports that one could not be measured.
	InputSeconds    float64
	DurationUnknown bool
	// Output reports that the client asked for spoken output.
	Output bool
}

// UnattributedTokens counts tokens that a provider reported without their modality.
type UnattributedTokens struct {
	Prompt, Completion int
}

// TextOfSpokenReply returns how many output tokens are text that came with audio, for a
// tariff that does not charge them. It takes no parameters. Reasoning is not counted,
// also where the provider includes it in the text. A usage that sums several receipts
// must carry the count, because a receipt without audio pays for its text.
func (u *Usage) TextOfSpokenReply() int {
	if u.SpokenReplyText != nil {
		return max(*u.SpokenReplyText, 0)
	}
	details := u.CompletionTokensDetails
	if u.Unattributed != nil || details == nil || details.AudioTokens <= 0 {
		return 0
	}
	return max(min(details.TextTokens, u.CompletionTokens-details.AudioTokens-max(details.ReasoningTokens, 0)), 0)
}

// RequestedAudio returns the audio that a Chat Completions request exchanges. It
// takes no parameters and does not modify the request.
func (r *GeneralOpenAIRequest) RequestedAudio() RequestAudio {
	var audio RequestAudio
	if r == nil {
		return audio
	}
	for _, modality := range r.Modalities {
		audio.Output = audio.Output || strings.EqualFold(strings.TrimSpace(modality), audioModality)
	}
	audio.Input = len(r.InputRecordings()) > 0
	return audio
}

// InputRecordings returns the payload of every input_audio part of the conversation: the
// base64 data of OpenAI's object, or the text of providers such as Mistral, which take
// base64, a data URL or a link (https://docs.mistral.ai/api/endpoint/chat). It takes no
// parameters. A malformed part has an empty payload.
func (r *GeneralOpenAIRequest) InputRecordings() []string {
	if r == nil {
		return nil
	}
	var recordings []string
	for _, message := range r.Messages {
		switch parts := message.Content.(type) {
		case []MessageContent:
			for _, part := range parts {
				recordings = appendRecording(recordings, part)
			}
		case []any:
			for _, raw := range parts {
				recordings = appendRecording(recordings, raw)
			}
		}
	}
	return recordings
}

// appendRecording adds the payload of one content part to recordings when the part is a
// recording. Parameters: recordings is the list and raw a typed or decoded part.
// Returns: the list.
func appendRecording(recordings []string, raw any) []string {
	switch part := raw.(type) {
	case MessageContent:
		if part.Type != ContentTypeInputAudio {
			return recordings
		}
		if part.InputAudio == nil {
			return append(recordings, "")
		}
		return append(recordings, part.InputAudio.Data)
	case map[string]any:
		if kind, _ := part["type"].(string); kind != ContentTypeInputAudio {
			return recordings
		}
		payload := ""
		switch audio := part["input_audio"].(type) {
		case string:
			payload = audio
		case map[string]any:
			payload, _ = audio["data"].(string)
		}
		return append(recordings, payload)
	}
	return recordings
}
