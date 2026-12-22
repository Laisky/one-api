package realtime

import (
	"math"

	"github.com/Laisky/errors/v2"
)

// openAIResponsesUsage is the Responses API usage object nested in backend and
// decision receipts. Cached and written tokens are included in Input.
type openAIResponsesUsage struct {
	Input        *int64 `json:"input_tokens"`
	Output       *int64 `json:"output_tokens"`
	Total        *int64 `json:"total_tokens"`
	InputDetails *struct {
		Cached      int64 `json:"cached_tokens"`
		CacheWrite  int64 `json:"cache_write_tokens"`
		WriteDetail *struct {
			TTL30m int64 `json:"ttl_30m_tokens"`
			TTL12h int64 `json:"ttl_12h_tokens"`
		} `json:"cache_write_tokens_details"`
	} `json:"input_tokens_details"`
	OutputDetails *struct {
		Reasoning int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// decodeOpenAIResponsesUsage normalizes a Responses usage object. The provider
// bills image and audio input inside input_tokens at the text rate and reports
// no modality split, so every input token is text. Parameters: usage is the
// receipt. Returns: validated tokens or a classifiable error; a write whose
// lifetime is not explained by the breakdown counts as the costlier extended one.
func decodeOpenAIResponsesUsage(usage *openAIResponsesUsage) (Tokens, error) {
	if usage.Input == nil || usage.Output == nil {
		return Tokens{}, errors.Wrap(ErrIncompleteUsage, "GPT-Live backend usage lacks input/output counts")
	}
	t := Tokens{Input: *usage.Input, Output: *usage.Output}
	if t.Input < 0 || t.Output < 0 || t.Input > math.MaxInt64-t.Output {
		return Tokens{}, errors.Wrap(ErrInvalidUsage, "invalid GPT-Live backend token count")
	}
	if usage.Total != nil && *usage.Total != t.Input+t.Output {
		return Tokens{}, errors.Wrap(ErrInvalidUsage, "inconsistent GPT-Live backend total tokens")
	}
	t.Text, t.OutputText = t.Input, t.Output
	if d := usage.InputDetails; d != nil {
		if d.Cached < 0 || d.CacheWrite < 0 || d.Cached > t.Input {
			return Tokens{}, errors.Wrap(ErrInvalidUsage, "invalid GPT-Live backend input detail")
		}
		t.CachedText, t.CacheWrite = d.Cached, d.CacheWrite
		if ttl := d.WriteDetail; ttl != nil {
			if ttl.TTL30m < 0 || ttl.TTL12h < 0 {
				return Tokens{}, errors.Wrap(ErrInvalidUsage, "invalid GPT-Live backend cache-write detail")
			}
			writes := max(d.CacheWrite, ttl.TTL30m+ttl.TTL12h)
			t.CacheWrite = min(ttl.TTL30m, writes)
			t.CacheWriteLong = writes - t.CacheWrite
		}
	}
	if d := usage.OutputDetails; d != nil && d.Reasoning > 0 {
		t.ReasoningTokens = min(d.Reasoning, t.OutputText)
	}
	return t, errors.Wrap(t.Validate(), "validate GPT-Live backend usage")
}
