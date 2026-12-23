package openai

import (
	"encoding/json"
	"maps"
	"math"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// ResponseAPIUsage represents the usage information structure for Response API
// Response API uses different field names than Chat Completions API
type ResponseAPIUsage struct {
	InputTokens         int                             `json:"input_tokens"`
	OutputTokens        int                             `json:"output_tokens"`
	TotalTokens         int                             `json:"total_tokens"`
	InputTokensDetails  *ResponseAPIInputTokensDetails  `json:"input_tokens_details,omitempty"`
	OutputTokensDetails *ResponseAPIOutputTokensDetails `json:"output_tokens_details,omitempty"`
	CacheWriteTokens    int                             `json:"cache_write_tokens,omitempty"`
	CacheWrite5mTokens  int                             `json:"cache_write_5m_tokens,omitempty"`
	CacheWrite1hTokens  int                             `json:"cache_write_1h_tokens,omitempty"`
	CacheWrite12hTokens int                             `json:"cache_write_12h_tokens,omitempty"`
}

// ResponseAPIInputTokensDetails models the nested usage block returned by the OpenAI Response API.
// The schema is not stable yet (especially for web-search fields), so we keep a map of additional
// properties while still projecting the common fields into strong types.
type ResponseAPIInputTokensDetails struct {
	CachedTokens            int                                 `json:"cached_tokens,omitempty"`
	AudioTokens             int                                 `json:"audio_tokens,omitempty"`
	TextTokens              int                                 `json:"text_tokens,omitempty"`
	ImageTokens             int                                 `json:"image_tokens,omitempty"`
	CacheWriteTokens        int                                 `json:"cache_write_tokens,omitempty"`
	CacheWriteTokensDetails *model.UsageCacheWriteTokensDetails `json:"cache_write_tokens_details,omitempty"`
	WebSearch               any                                 `json:"web_search,omitempty"`
	additional              map[string]any
}

// ResponseAPIOutputTokensDetails models the completion-side usage details returned by the Response API.
type ResponseAPIOutputTokensDetails struct {
	ReasoningTokens          int `json:"reasoning_tokens,omitempty"`
	AudioTokens              int `json:"audio_tokens,omitempty"`
	AcceptedPredictionTokens int `json:"accepted_prediction_tokens,omitempty"`
	RejectedPredictionTokens int `json:"rejected_prediction_tokens,omitempty"`
	TextTokens               int `json:"text_tokens,omitempty"`
	CachedTokens             int `json:"cached_tokens,omitempty"`
	additional               map[string]any
}

// UnmarshalJSON decodes input token details, projecting the known counters and
// keeping unknown members for a lossless re-encode. It returns a wrapped decode error.
func (d *ResponseAPIInputTokensDetails) UnmarshalJSON(data []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return errors.Wrap(err, "unmarshal input tokens details")
	}

	// Reset existing values so the struct can be reused.
	*d = ResponseAPIInputTokensDetails{}
	takeCounters(raw, map[string]*int{
		"cached_tokens":      &d.CachedTokens,
		"audio_tokens":       &d.AudioTokens,
		"text_tokens":        &d.TextTokens,
		"image_tokens":       &d.ImageTokens,
		"cache_write_tokens": &d.CacheWriteTokens,
	})
	if detail, ok := raw["cache_write_tokens_details"].(map[string]any); ok {
		d.CacheWriteTokensDetails = &model.UsageCacheWriteTokensDetails{
			TTL30mTokens: coerceNonNegativeInt(detail["ttl_30m_tokens"]),
			TTL12hTokens: coerceNonNegativeInt(detail["ttl_12h_tokens"]),
		}
	}
	d.WebSearch = raw["web_search"]
	delete(raw, "cache_write_tokens_details")
	delete(raw, "web_search")
	if len(raw) > 0 {
		d.additional = raw
	}
	return nil
}

// takeCounters moves token counters out of a decoded details object. Parameters: raw is the
// object, which keeps only the other members; counters holds the target of each member.
func takeCounters(raw map[string]any, counters map[string]*int) {
	for name, counter := range counters {
		*counter = coerceNonNegativeInt(raw[name])
		delete(raw, name)
	}
}

// addCounters adds the counters that are not zero to a details object. Parameters: raw is
// changed in place; counters holds the value of each member.
func addCounters(raw map[string]any, counters map[string]int) {
	for name, count := range counters {
		if count != 0 {
			raw[name] = count
		}
	}
}

// MarshalJSON serializes input token details and always includes the required cached and cache-write token counts.
// It accepts the receiver as input details and returns JSON bytes or a serialization error.
func (d ResponseAPIInputTokensDetails) MarshalJSON() ([]byte, error) {
	raw := make(map[string]any, len(d.additional)+6)
	maps.Copy(raw, d.additional)
	raw["cached_tokens"] = d.CachedTokens
	addCounters(raw, map[string]int{
		"audio_tokens": d.AudioTokens,
		"text_tokens":  d.TextTokens,
		"image_tokens": d.ImageTokens,
	})
	if d.WebSearch != nil {
		raw["web_search"] = d.WebSearch
	}
	// cache_write_tokens is a required counter in current SDK typings, so it
	// is always written (0 when the provider reported no cache writes).
	raw["cache_write_tokens"] = d.CacheWriteTokens
	if d.CacheWriteTokensDetails != nil {
		raw["cache_write_tokens_details"] = d.CacheWriteTokensDetails
	}

	data, err := json.Marshal(raw)
	if err != nil {
		return nil, errors.Wrap(err, "marshal response API input token details")
	}
	return data, nil
}

// WebSearchInvocationCount extracts the number of billable web search invocations recorded in the
// input token details payload returned by the Responses API. The upstream schema is still evolving,
// so this helper defensively inspects several possible representations (numeric counters, strings,
// or nested structures containing request entries).
func (d *ResponseAPIInputTokensDetails) WebSearchInvocationCount() int {
	if d == nil {
		return 0
	}
	return extractWebSearchInvocationCount(d.WebSearch)
}

// UnmarshalJSON decodes output token details, projecting the known counters and
// keeping unknown members for a lossless re-encode. It returns a wrapped decode error.
func (d *ResponseAPIOutputTokensDetails) UnmarshalJSON(data []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return errors.Wrap(err, "unmarshal output tokens details")
	}

	*d = ResponseAPIOutputTokensDetails{}
	takeCounters(raw, map[string]*int{
		"reasoning_tokens":           &d.ReasoningTokens,
		"audio_tokens":               &d.AudioTokens,
		"accepted_prediction_tokens": &d.AcceptedPredictionTokens,
		"rejected_prediction_tokens": &d.RejectedPredictionTokens,
		"text_tokens":                &d.TextTokens,
		"cached_tokens":              &d.CachedTokens,
	})
	if len(raw) > 0 {
		d.additional = raw
	}
	return nil
}

// MarshalJSON serializes output token details and always includes the required reasoning token count.
// It accepts the receiver as output details and returns JSON bytes or a serialization error.
func (d ResponseAPIOutputTokensDetails) MarshalJSON() ([]byte, error) {
	raw := make(map[string]any, len(d.additional)+6)
	maps.Copy(raw, d.additional)
	raw["reasoning_tokens"] = d.ReasoningTokens
	addCounters(raw, map[string]int{
		"audio_tokens":               d.AudioTokens,
		"accepted_prediction_tokens": d.AcceptedPredictionTokens,
		"rejected_prediction_tokens": d.RejectedPredictionTokens,
		"text_tokens":                d.TextTokens,
		"cached_tokens":              d.CachedTokens,
	})

	data, err := json.Marshal(raw)
	if err != nil {
		return nil, errors.Wrap(err, "marshal response API output token details")
	}
	return data, nil
}

// extractWebSearchInvocationCount normalizes disparate web search metadata structures into a
// concrete invocation count. OpenAI has experimented with multiple shapes (numeric counters,
// nested maps, or arrays), so we need to support all forms without failing hard on unknown data.
func extractWebSearchInvocationCount(raw any) int {
	switch v := raw.(type) {
	case []any:
		total := 0
		for _, item := range v {
			total += max(extractWebSearchInvocationCount(item), 0)
		}
		if total == 0 {
			return len(v)
		}
		return total
	case map[string]any:
		// Prefer well-known counter keys first to avoid double counting.
		for _, key := range []string{"requests", "request_count", "count", "total_requests", "queries", "query_count", "calls", "invocations"} {
			for actualKey, value := range v {
				if strings.EqualFold(actualKey, key) {
					if count := extractWebSearchInvocationCount(value); count > 0 {
						return count
					}
				}
			}
		}
		// As a defensive fallback, inspect remaining values and return the first positive count.
		for _, value := range v {
			if count := extractWebSearchInvocationCount(value); count > 0 {
				return count
			}
		}
		return 0
	default:
		if count := decodedNumber(raw); count > 0 {
			return int(math.Round(count))
		}
		return 0
	}
}

// toModel converts input token details to the canonical prompt details, or nil
// for nil details.
func (d *ResponseAPIInputTokensDetails) toModel() *model.UsagePromptTokensDetails {
	if d == nil {
		return nil
	}

	details := &model.UsagePromptTokensDetails{
		CachedTokens:            d.CachedTokens,
		AudioTokens:             d.AudioTokens,
		TextTokens:              d.TextTokens,
		ImageTokens:             d.ImageTokens,
		CacheWriteTokens:        d.CacheWriteTokens,
		CacheWriteTokensDetails: d.CacheWriteTokensDetails,
	}
	return details
}

// toModel converts output token details to the canonical completion details,
// or nil for nil details.
func (d *ResponseAPIOutputTokensDetails) toModel() *model.UsageCompletionTokensDetails {
	if d == nil {
		return nil
	}

	return &model.UsageCompletionTokensDetails{
		ReasoningTokens:          d.ReasoningTokens,
		AudioTokens:              d.AudioTokens,
		AcceptedPredictionTokens: d.AcceptedPredictionTokens,
		RejectedPredictionTokens: d.RejectedPredictionTokens,
		TextTokens:               d.TextTokens,
		CachedTokens:             d.CachedTokens,
	}
}

// newResponseAPIInputTokensDetailsFromModel converts canonical prompt details to
// Responses input token details without aliasing them, or returns nil for nil.
func newResponseAPIInputTokensDetailsFromModel(details *model.UsagePromptTokensDetails) *ResponseAPIInputTokensDetails {
	if details == nil {
		return nil
	}

	converted := &ResponseAPIInputTokensDetails{
		CachedTokens:     details.CachedTokens,
		AudioTokens:      details.AudioTokens,
		TextTokens:       details.TextTokens,
		ImageTokens:      details.ImageTokens,
		CacheWriteTokens: details.CacheWriteTokens,
	}
	if details.CacheWriteTokensDetails != nil {
		// Do not alias the mutable canonical usage object.
		ttl := *details.CacheWriteTokensDetails
		converted.CacheWriteTokensDetails = &ttl
	}
	return converted
}

// newResponseAPIOutputTokensDetailsFromModel converts canonical completion
// details to Responses output token details, or returns nil for nil.
func newResponseAPIOutputTokensDetailsFromModel(details *model.UsageCompletionTokensDetails) *ResponseAPIOutputTokensDetails {
	if details == nil {
		return nil
	}

	return &ResponseAPIOutputTokensDetails{
		ReasoningTokens:          details.ReasoningTokens,
		AudioTokens:              details.AudioTokens,
		AcceptedPredictionTokens: details.AcceptedPredictionTokens,
		RejectedPredictionTokens: details.RejectedPredictionTokens,
		TextTokens:               details.TextTokens,
		CachedTokens:             details.CachedTokens,
	}
}

// decodedNumber reads a number that a provider wrote as a JSON number or inside a string.
// Parameters: value is a value of a decoded JSON document. Returns: 0 for anything else.
func decodedNumber(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case string:
		if number, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return number
		}
	}
	return 0
}

// coerceNonNegativeInt reads a JSON-decoded counter as a non-negative int,
// returning 0 for missing, negative or non-numeric values.
func coerceNonNegativeInt(value any) int {
	return int(max(decodedNumber(value), 0))
}

// ToModelUsage converts ResponseAPIUsage to model.Usage for compatibility. Tokens
// that the provider counted only in the total are added to the counter they belong to.
func (r *ResponseAPIUsage) ToModelUsage() *model.Usage {
	if r == nil {
		return nil
	}

	usage := &model.Usage{
		PromptTokens:        r.InputTokens,
		CompletionTokens:    r.OutputTokens,
		TotalTokens:         r.TotalTokens,
		CacheWriteTokens:    r.CacheWriteTokens,
		CacheWrite5mTokens:  r.CacheWrite5mTokens,
		CacheWrite1hTokens:  r.CacheWrite1hTokens,
		CacheWrite12hTokens: r.CacheWrite12hTokens,
	}
	usage.PromptTokensDetails = r.InputTokensDetails.toModel()
	usage.CompletionTokensDetails = r.OutputTokensDetails.toModel()
	usage.RestateFromTotal()
	usage.NormalizeCacheWriteTokens()
	return usage
}

// restatedBody returns the provider's JSON for the client with r's counters in
// OpenAI semantics. Parameters: raw is the Responses object or event that carried r.
// Returns: raw itself when the provider already counts that way.
func (r *ResponseAPIUsage) restatedBody(raw []byte) []byte {
	usage := r.ToModelUsage()
	if usage == nil || (usage.PromptTokens == r.InputTokens && usage.CompletionTokens == r.OutputTokens) {
		return raw
	}
	return model.RewriteUsageCounters(raw, usage)
}

// SettlementReceipt converts the usage of one finished Responses API response to
// a receipt that is priced on its own, so every turn of a WebSocket session keeps
// its own processing tier, context tier and cache-write lifetimes. Append it to
// model.Usage.SettlementReceipts as is: merging turns would add their prompts and
// select a costlier context tier. Parameters: reported is the service_tier of the
// response and requested the one stated in the request, which prices the turn
// when the provider reports none. Returns: the receipt, empty for nil usage.
func (r *ResponseAPIUsage) SettlementReceipt(reported, requested string) model.UsageReceipt {
	usage := r.ToModelUsage()
	if usage == nil {
		return model.UsageReceipt{}
	}
	tier := strings.TrimSpace(reported)
	if tier == "" {
		tier = strings.TrimSpace(requested)
	}
	receipt := model.UsageReceipt{
		PromptTokens: max(usage.PromptTokens, 0), CompletionTokens: max(usage.CompletionTokens, 0),
		CacheWrite5mTokens: max(usage.CacheWrite5mTokens, 0), CacheWrite1hTokens: max(usage.CacheWrite1hTokens, 0),
		CacheWrite12hTokens: max(usage.CacheWrite12hTokens, 0), ServiceTier: tier,
	}
	if usage.PromptTokensDetails != nil {
		receipt.CachedTokens = max(usage.PromptTokensDetails.CachedTokens, 0)
	}
	usage.PromptCache = model.PromptCacheIncluded
	if usage.PromptIncludesCacheBuckets("") {
		// Receipts count uncached input only. An inconsistent provider receipt
		// keeps its whole input, so it is never under-billed.
		receipt.PromptTokens = max(receipt.PromptTokens-receipt.CachedTokens-receipt.CacheWrite5mTokens-
			receipt.CacheWrite1hTokens-receipt.CacheWrite12hTokens, 0)
	}
	return receipt
}

// FromModelUsage converts model.Usage to ResponseAPIUsage for compatibility.
func (r *ResponseAPIUsage) FromModelUsage(usage *model.Usage) *ResponseAPIUsage {
	if usage == nil {
		return nil
	}

	// The top-level counter is an aggregate. Use a saturating sum to
	// preserve both write lifetimes without overflowing on malformed usage.
	totalWrites := max(0, usage.CacheWrite5mTokens)
	writes12h := max(0, usage.CacheWrite12hTokens)
	if writes12h > int(^uint(0)>>1)-totalWrites {
		totalWrites = int(^uint(0) >> 1)
	} else {
		totalWrites += writes12h
	}
	converted := &ResponseAPIUsage{
		InputTokens:         usage.PromptTokens,
		OutputTokens:        usage.CompletionTokens,
		TotalTokens:         usage.TotalTokens,
		InputTokensDetails:  newResponseAPIInputTokensDetailsFromModel(usage.PromptTokensDetails),
		OutputTokensDetails: newResponseAPIOutputTokensDetailsFromModel(usage.CompletionTokensDetails),
		CacheWriteTokens:    totalWrites,
		CacheWrite1hTokens:  usage.CacheWrite1hTokens,
		CacheWrite12hTokens: usage.CacheWrite12hTokens,
	}
	if writes12h > 0 {
		if converted.InputTokensDetails == nil {
			converted.InputTokensDetails = &ResponseAPIInputTokensDetails{}
		}
		if converted.InputTokensDetails.CacheWriteTokensDetails == nil {
			converted.InputTokensDetails.CacheWriteTokensDetails = &model.UsageCacheWriteTokensDetails{
				TTL30mTokens: max(0, usage.CacheWrite5mTokens),
				TTL12hTokens: writes12h,
			}
		}
		converted.InputTokensDetails.CacheWriteTokens = max(converted.InputTokensDetails.CacheWriteTokens, totalWrites)
	}

	return converted
}
