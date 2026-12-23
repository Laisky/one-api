package realtime

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"

	"github.com/Laisky/errors/v2"
)

// GeminiModalityCount is a provider-reported partition, never a locally tokenized
// transcript or a duration estimate.
type GeminiModalityCount struct {
	Modality string `json:"modality"`
	Count    int64  `json:"tokenCount"`
}

// GeminiUsageMetadata preserves the independent usage counters in Google's Live
// API. Protobuf JSON may omit a zero; pointers mark the counts where that matters.
type GeminiUsageMetadata struct {
	Prompt          int64                 `json:"promptTokenCount"`
	Response        *int64                `json:"responseTokenCount"`
	Total           *int64                `json:"totalTokenCount"`
	Cached          int64                 `json:"cachedContentTokenCount"`
	Thoughts        int64                 `json:"thoughtsTokenCount"`
	ToolPrompt      int64                 `json:"toolUsePromptTokenCount"`
	PromptDetails   []GeminiModalityCount `json:"promptTokensDetails"`
	ResponseDetails []GeminiModalityCount `json:"responseTokensDetails"`
	CacheDetails    []GeminiModalityCount `json:"cacheTokensDetails"`
	ToolDetails     []GeminiModalityCount `json:"toolUsePromptTokensDetails"`
	// Candidates and CandidateDetails are the names Vertex AI gives Response and
	// ResponseDetails.
	Candidates       *int64                `json:"candidatesTokenCount"`
	CandidateDetails []GeminiModalityCount `json:"candidatesTokensDetails"`
}

// mergeResponseNames folds Vertex AI's names of the response counters into the Gemini
// Developer API's, and sets a response count that neither states to zero. Parameters: none
// beyond the receipt. Returns: ErrInvalidUsage when a receipt states both and they differ,
// because neither can then be trusted.
func (u *GeminiUsageMetadata) mergeResponseNames() error {
	u.Response = cmp.Or(u.Response, u.Candidates, new(int64))
	if u.Candidates != nil && *u.Candidates != *u.Response {
		return errors.Wrap(ErrInvalidUsage, "Gemini response counts differ")
	}
	if len(u.ResponseDetails) == 0 {
		u.ResponseDetails = u.CandidateDetails
	}
	if len(u.CandidateDetails) != 0 && !slices.Equal(u.CandidateDetails, u.ResponseDetails) {
		return errors.Wrap(ErrInvalidUsage, "Gemini response partitions differ")
	}
	return nil
}

// DecodeGeminiUsage validates and partitions a Live receipt. Parameters: raw is
// the upstream usageMetadata object. Returns: a record or a classifiable error.
//
// Google documents two meanings of totalTokenCount and real sessions send both: with
// and without thinking and tool-use tokens. Every captured receipt whose total leaves
// them out reports them outside the prompt and response counts as well, so they are
// always charged in addition, and so is a part of the total that no counter explains.
// Only a total below prompt plus response contradicts itself. Tokens without a modality
// stay unallocated and are priced at the dearest one. Cached tokens are part of the
// prompt. Their attributed part is kept, because some models discount it; a part without a
// modality costs full price.
// Transcriptions are already in the provider's TEXT partition and never tokenized again.
func DecodeGeminiUsage(raw json.RawMessage) (Record, error) {
	if err := ValidateGeminiJSON(raw); err != nil {
		return Record{}, err
	}
	var u GeminiUsageMetadata
	if err := json.Unmarshal(raw, &u); err != nil {
		return Record{}, errors.Wrap(ErrInvalidUsage, "invalid Gemini usage metadata")
	}
	if u.Total == nil {
		return Record{}, errors.Wrap(ErrIncompleteUsage, "Gemini usage lacks aggregate counts")
	}
	if err := u.mergeResponseNames(); err != nil {
		return Record{}, err
	}
	for _, n := range []int64{u.Prompt, *u.Response, *u.Total, u.Cached, u.Thoughts, u.ToolPrompt} {
		if n < 0 || n > math.MaxInt32 {
			return Record{}, errors.Wrap(ErrInvalidUsage, "Gemini count outside int32 range")
		}
	}
	unexplained := *u.Total - u.Prompt - *u.Response
	if unexplained < 0 {
		return Record{}, errors.Wrap(ErrInvalidUsage, "Gemini total is below its prompt and response counts")
	}
	unexplained = max(unexplained-u.Thoughts-u.ToolPrompt, 0)
	if u.Cached > u.Prompt {
		return Record{}, errors.Wrap(ErrInvalidUsage, "Gemini cached count exceeds the prompt count")
	}
	in, inRemainder, err := geminiPartition(u.PromptDetails, u.Prompt, false)
	if err != nil {
		return Record{}, err
	}
	tool, toolRemainder, err := geminiPartition(u.ToolDetails, u.ToolPrompt, false)
	if err != nil {
		return Record{}, err
	}
	out, outRemainder, err := geminiPartition(u.ResponseDetails, *u.Response, true)
	if err != nil {
		return Record{}, err
	}
	cached, _, err := geminiPartition(u.CacheDetails, u.Cached, false)
	if err != nil {
		return Record{}, err
	}
	t := Tokens{
		Input: u.Prompt + u.ToolPrompt, Text: in[0] + tool[0], Audio: in[1] + tool[1], Image: in[2] + tool[2],
		Video: in[3] + tool[3], Unallocated: inRemainder + toolRemainder,
		Output: *u.Response + u.Thoughts + unexplained, OutputText: out[0] + u.Thoughts, OutputAudio: out[1],
		OutputUnallocated: outRemainder + unexplained, OutputVideo: out[3], ReasoningTokens: u.Thoughts,
	}
	t.CachedText, t.CachedAudio = min(cached[0], t.Text), min(cached[1], t.Audio)
	t.CachedImage, t.CachedVideo = min(cached[2], t.Image), min(cached[3], t.Video)
	if err := t.Validate(); err != nil {
		return Record{}, err
	}
	return Record{Tokens: t}, nil
}

// geminiModalities names the modalities in the order of geminiPartition's counts.
var geminiModalities = []string{"TEXT", "AUDIO", "IMAGE", "VIDEO"}

// geminiPartition validates a disjoint modality partition. Parameters: details
// contains upstream counts, total is its parent, and output restricts the
// modalities a response may be attributed to. Returns: text/audio/image/video
// counts, the remainder of total that no known modality claimed, and an error
// for a structurally impossible partition. A modality Google adds later, such as
// DOCUMENT or MODALITY_UNSPECIFIED, stays in the remainder instead of ending a
// paid session; only counts that contradict their parent are rejected. For a
// response, IMAGE and VIDEO counts are reported but stay in the remainder:
// only video output has a tariff field (video.output_token_ratio), and pricing
// reads the explicit VIDEO count as a subset of that remainder.
func geminiPartition(details []GeminiModalityCount, total int64, output bool) ([4]int64, int64, error) {
	var result [4]int64
	if len(details) > 8 {
		return result, 0, errors.Wrap(ErrInvalidUsage, "too many Gemini modalities")
	}
	var seen [4]bool
	unreported, remaining := total, total
	for _, d := range details {
		i := slices.Index(geminiModalities, d.Modality)
		unattributed := i < 0 || output && i > 1
		if d.Count < 0 || d.Count > unreported || !unattributed && seen[i] {
			return result, 0, errors.Wrap(ErrInvalidUsage, "invalid Gemini modality partition")
		}
		unreported -= d.Count
		if i >= 0 {
			result[i] += d.Count
		}
		if !unattributed {
			seen[i] = true
			remaining -= d.Count
		}
	}
	return result, remaining, nil
}
