package realtime

import (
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
// API. Pointers distinguish an omitted aggregate from a reported zero.
type GeminiUsageMetadata struct {
	Prompt          *int64                `json:"promptTokenCount"`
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
// Developer API's. Parameters: none beyond the receipt. Returns: ErrInvalidUsage when a
// receipt states both and they differ, because neither can then be trusted.
func (u *GeminiUsageMetadata) mergeResponseNames() error {
	switch {
	case u.Response == nil:
		u.Response = u.Candidates
	case u.Candidates != nil && *u.Candidates != *u.Response:
		return errors.Wrap(ErrInvalidUsage, "Gemini response counts differ")
	}
	switch {
	case len(u.ResponseDetails) == 0:
		u.ResponseDetails = u.CandidateDetails
	case len(u.CandidateDetails) != 0 && !slices.Equal(u.CandidateDetails, u.ResponseDetails):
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
	// Protobuf JSON may omit zero-valued scalar fields. Accept an omitted
	// prompt/response only as zero; the aggregate must still cover both.
	var zero int64
	if u.Prompt == nil {
		u.Prompt = &zero
	}
	if u.Response == nil {
		u.Response = &zero
	}
	for _, n := range []int64{*u.Prompt, *u.Response, *u.Total, u.Cached, u.Thoughts, u.ToolPrompt} {
		if n < 0 || n > math.MaxInt32 {
			return Record{}, errors.Wrap(ErrInvalidUsage, "Gemini count outside int32 range")
		}
	}
	if *u.Total < *u.Prompt+*u.Response {
		return Record{}, errors.Wrap(ErrInvalidUsage, "Gemini total is below its prompt and response counts")
	}
	if u.Cached > *u.Prompt {
		return Record{}, errors.Wrap(ErrInvalidUsage, "Gemini cached count exceeds the prompt count")
	}
	in, inRemainder, err := geminiPartition(u.PromptDetails, *u.Prompt, false)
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
	unexplained := max(*u.Total-*u.Prompt-*u.Response-u.Thoughts-u.ToolPrompt, 0)
	t := Tokens{
		Input: *u.Prompt + u.ToolPrompt, Text: in[0] + tool[0], Audio: in[1] + tool[1], Image: in[2] + tool[2],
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
	var reported, attributed int64
	for _, d := range details {
		i := -1
		switch d.Modality {
		case "TEXT":
			i = 0
		case "AUDIO":
			i = 1
		case "IMAGE":
			i = 2
		case "VIDEO":
			i = 3
		}
		if output && i > 1 {
			// An IMAGE or VIDEO response (for example a Live avatar) stays
			// unattributed rather than silently priced as audio. Its explicit
			// count is kept so pricing can apply an operator video output
			// price, or flag the receipt instead of settling it as exact.
			if d.Count < 0 || d.Count > total-reported {
				return result, 0, errors.Wrap(ErrInvalidUsage, "invalid Gemini modality partition")
			}
			reported += d.Count
			result[i] += d.Count
			continue
		}
		if d.Count < 0 || d.Count > total-reported || (i >= 0 && seen[i]) {
			return result, 0, errors.Wrap(ErrInvalidUsage, "invalid Gemini modality partition")
		}
		reported += d.Count
		if i >= 0 {
			seen[i] = true
			result[i] = d.Count
			attributed += d.Count
		}
	}
	// Counts under a modality this build does not price stay in the remainder
	// together with the counts the provider never broke down at all.
	return result, total - attributed, nil
}
