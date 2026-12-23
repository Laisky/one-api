package openai

import (
	"math"

	rmodel "github.com/Laisky/one-api/relay/model"
)

// addRealtimeReceipt adds one receipt of a session without a ledger to the session's
// usage. The totals stay what the provider reported. A receipt's tokens without a
// modality are counted here, one receipt at a time: the breakdowns and totals of the
// whole session cannot tell them from the text of another receipt.
// Parameters: u is the session's usage and receipt the decoded usage object.
// Returns: none.
func addRealtimeReceipt(u *rmodel.Usage, receipt map[string]any) {
	if u.Unattributed == nil {
		u.Unattributed = &rmodel.UnattributedTokens{}
	}
	input, hasInputDetails := receipt["input_token_details"].(map[string]any)
	prompt := readRealtimeTokens(receipt, "input_tokens", input)
	u.PromptTokens += prompt.total
	u.Unattributed.Prompt += prompt.unattributed
	if hasInputDetails {
		if u.PromptTokensDetails == nil {
			u.PromptTokensDetails = &rmodel.UsagePromptTokensDetails{}
		}
		u.PromptTokensDetails.CachedTokens += min(realtimeTokenCount(input, "cached_tokens"), prompt.total)
		u.PromptTokensDetails.AudioTokens += prompt.audio
		u.PromptTokensDetails.TextTokens += prompt.text
	}

	output, hasOutputDetails := receipt["output_token_details"].(map[string]any)
	completion := readRealtimeTokens(receipt, "output_tokens", output)
	u.CompletionTokens += completion.total
	u.Unattributed.Completion += completion.unattributed
	if hasOutputDetails {
		if u.CompletionTokensDetails == nil {
			u.CompletionTokensDetails = &rmodel.UsageCompletionTokensDetails{}
		}
		u.CompletionTokensDetails.AudioTokens += completion.audio
		u.CompletionTokensDetails.TextTokens += completion.text
	}
	u.TotalTokens += realtimeTokenCount(receipt, "total_tokens")
}

// realtimeTokens is one direction of one receipt; total is the sum of the others.
type realtimeTokens struct {
	total, text, audio, unattributed int
}

// readRealtimeTokens reads one direction of a receipt. Parameters: receipt is the usage
// object, totalKey names its total and details is the breakdown, which may be nil.
// Returns: the counts. A breakdown replaces a missing total, and one that exceeds the
// total contradicts it, so that all tokens stay unattributed.
func readRealtimeTokens(receipt map[string]any, totalKey string, details map[string]any) realtimeTokens {
	tokens := realtimeTokens{
		total: realtimeTokenCount(receipt, totalKey),
		text:  realtimeTokenCount(details, "text_tokens"),
		audio: realtimeTokenCount(details, "audio_tokens"),
	}
	stated := tokens.text + tokens.audio
	if tokens.total == 0 {
		tokens.total = stated
	}
	if stated > tokens.total {
		tokens.text, tokens.audio, stated = 0, 0, 0
	}
	tokens.unattributed = tokens.total - stated
	return tokens
}

// realtimeTokenCount reads a token count. Parameters: object is a decoded JSON object,
// which may be nil, and key names the count. Returns: the count, zero for a missing,
// negative or non-numeric one, limited so that sums cannot overflow.
func realtimeTokenCount(object map[string]any, key string) int {
	count, _ := object[key].(float64)
	return int(min(max(count, 0), math.MaxInt32))
}
