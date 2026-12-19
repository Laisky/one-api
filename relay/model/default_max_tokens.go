package model

import "github.com/Laisky/one-api/common/config"

// FallbackMaxTokens returns the output-token limit a converter sends upstream
// when the client set none. It is the gateway-resolved DefaultMaxTokens, which
// is min(model maximum output, DEFAULT_MAX_TOKEN), or DEFAULT_MAX_TOKEN itself
// when the request was never resolved (direct converter calls). Parameters: r
// is the canonical request and may be nil. Returns a positive token count when
// DEFAULT_MAX_TOKEN is valid.
func (r *GeneralOpenAIRequest) FallbackMaxTokens() int {
	if r != nil && r.DefaultMaxTokens > 0 {
		return r.DefaultMaxTokens
	}
	return config.DefaultMaxToken
}

// ExplicitMaxOutputTokens returns the caller's nonzero Chat limit, preferring
// max_completion_tokens. Zero means unspecified. Negative values are retained
// so callers that validate the limit do not accidentally turn them into defaults.
func (r *GeneralOpenAIRequest) ExplicitMaxOutputTokens() int {
	if r.MaxCompletionTokens != nil && *r.MaxCompletionTokens != 0 {
		return *r.MaxCompletionTokens
	}
	return r.MaxTokens
}
