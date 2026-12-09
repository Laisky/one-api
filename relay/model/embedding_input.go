package model

// EmbeddingInputModalities is a bit set of the non-text input modalities an
// admitted embedding request carried. Text is always applicable and has no bit.
type EmbeddingInputModalities uint8

const (
	// EmbeddingInputImage marks an image input (a URL, base64 data or an image part).
	EmbeddingInputImage EmbeddingInputModalities = 1 << iota
	// EmbeddingInputAudio marks an audio input.
	EmbeddingInputAudio
	// EmbeddingInputVideo marks a video input.
	EmbeddingInputVideo
	// EmbeddingInputDocument marks a document input such as a PDF or a file part.
	EmbeddingInputDocument
)

// EmbeddingMediaItems counts the non-text items of one admitted embedding
// request. Unknown counts items whose modality the gateway cannot classify; they
// are treated as possibly any modality, so they are priced at the highest one.
// Measured reports that the provider counted the items' tokens before dispatch
// (for example Gemini countTokens), so no per-item allowance applies to them.
// It is server-only admission evidence and is never decoded from client JSON.
type EmbeddingMediaItems struct {
	Images    int
	Audios    int
	Videos    int
	Documents int
	Unknown   int
	Measured  bool
}

// Empty reports whether m is nil or counts no non-text item.
// It returns true when the request carried only text inputs.
func (m *EmbeddingMediaItems) Empty() bool {
	return m == nil || m.Images <= 0 && m.Audios <= 0 && m.Videos <= 0 && m.Documents <= 0 && m.Unknown <= 0
}

// Modalities returns the set of non-text modalities m proves the request carried.
// An unknown item could be any modality, so it sets every bit. A nil m returns 0.
func (m *EmbeddingMediaItems) Modalities() EmbeddingInputModalities {
	if m == nil {
		return 0
	}
	var set EmbeddingInputModalities
	if m.Images > 0 {
		set |= EmbeddingInputImage
	}
	if m.Audios > 0 {
		set |= EmbeddingInputAudio
	}
	if m.Videos > 0 {
		set |= EmbeddingInputVideo
	}
	if m.Documents > 0 {
		set |= EmbeddingInputDocument
	}
	if m.Unknown > 0 {
		set |= EmbeddingInputImage | EmbeddingInputAudio | EmbeddingInputVideo | EmbeddingInputDocument
	}
	return set
}

// Has reports whether every modality in want is present in m.
// It returns false for an empty want so callers never treat "nothing" as present.
func (m EmbeddingInputModalities) Has(want EmbeddingInputModalities) bool {
	return want != 0 && m&want == want
}
