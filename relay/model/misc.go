package model

import "github.com/Laisky/one-api/relay/realtime"

// Usage is the token usage information returned by OpenAI API.
type Usage struct {
	// NativeGoogleAudio is a validated native input receipt, not client JSON.
	// It keeps ordinary audio admission/settlement distinct from Live/output audio.
	NativeGoogleAudio *NativeGoogleAudioUsage `json:"-"`
	// BilledSearchUnits is an adaptor-validated non-token receipt. Nil means that
	// no valid search-unit count was received; public JSON cannot set this field.
	BilledSearchUnits *int64 `json:"-"`
	// BillingEstimateReason is server-only evidence that usage was conservatively
	// estimated rather than measured. Clients cannot supply it through JSON.
	BillingEstimateReason string `json:"-"`
	// OutputEstimate says how CompletionTokens was counted when the provider did
	// not report it. Settlement adds the reasoning such a count can have missed.
	OutputEstimate OutputEstimate `json:"-"`
	// CandidateImageTokens is an authoritative upstream count of generated IMAGE
	// candidate tokens. It remains private so public completion and total usage
	// continue to represent the unmodified provider receipt.
	CandidateImageTokens int `json:"-"`
	// ImageTokensBilledSeparately excludes only measured image candidate tokens
	// from ordinary completion-token pricing after a separate image fee was charged.
	// This is accounting-only and never changes publicly reported token usage.
	ImageTokensBilledSeparately int `json:"-"`
	// BillingEstimateQuotaFloor retains the original quote for accepted but
	// unmeasured work, independently of whether admission took a physical hold.
	// This is server-only evidence, never a client-controlled pricing dimension.
	BillingEstimateQuotaFloor int64 `json:"-"`
	// Realtime is server-only accounting evidence; clients cannot inject it via JSON.
	Realtime *realtime.Ledger `json:"-"`
	// RealtimeUnsettled counts the responses without final usage of a Realtime session
	// that keeps no ledger; nil when the session was not followed.
	RealtimeUnsettled *realtime.Unsettled `json:"-"`
	// Unattributed counts the tokens without a modality of a usage that sums several
	// receipts, whose totals and breakdowns no longer show them. It is nil when the
	// usage is one receipt.
	Unattributed *UnattributedTokens `json:"-"`
	// SpokenReplyText counts the output text of the receipts with spoken output in a
	// usage that sums several receipts. It is nil when the usage is one receipt.
	SpokenReplyText *int `json:"-"`
	// PromptCache is the producer's declaration of whether PromptTokens counts
	// the cache buckets. Adaptors that parse a wire format whose semantics are
	// fixed set it; readers then never guess from the model name. It is
	// server-only and never read from upstream or client JSON.
	PromptCache PromptCacheSemantics `json:"-"`
	// EmbeddingMedia is server-only admission evidence: the non-text items an
	// embedding request carried. Settlement prices receipt tokens the provider
	// did not attribute to a modality at the highest of these modalities' prices.
	EmbeddingMedia *EmbeddingMediaItems `json:"-"`
	// BillingUpperBoundReason labels a measured charge priced at the largest
	// amount consistent with a receipt that could not attribute its tokens to
	// modalities. Unlike BillingEstimateReason it never retains the reservation:
	// the receipt's own token count still bounds the charge.
	BillingUpperBoundReason string `json:"-"`
	// Omitting this field using 'omitempty' is crucial to avoid returning zero values
	// when conversion mechanisms are not employed, particularly in scenarios like image generation.
	//
	// TODO: With Go 1.24 ~ latest potentially supporting 'omitzero', do we need to use both 'omitempty' and 'omitzero' here?
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
	// CachedTokens captures a TOP-LEVEL cached-token count reported by some
	// providers (e.g. StepFun) directly under usage rather than nested inside
	// prompt_tokens_details. OpenAI and most providers omit this and instead
	// populate PromptTokensDetails.CachedTokens. Use NormalizeCachedTokens to
	// promote this value into the nested field so downstream billing only has
	// to read one location.
	CachedTokens int `json:"cached_tokens,omitempty"`
	// PromptCacheHitTokens and PromptCacheMissTokens capture DeepSeek's
	// provider-specific prompt-cache usage fields before normalization.
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens,omitempty"`
	// PromptAudioSeconds is the duration of the prompt's recordings, which Mistral
	// reports because it sells them by the minute.
	PromptAudioSeconds AudioSeconds `json:"prompt_audio_seconds,omitempty"`
	// AudioSecondsMissing counts the receipts of a usage that sums several receipts
	// whose PromptAudioSeconds the provider did not state.
	AudioSecondsMissing int `json:"-"`
	// PromptTokensDetails may be empty for some models
	PromptTokensDetails *UsagePromptTokensDetails `json:"prompt_tokens_details,omitempty"`
	// CompletionTokensDetails may be empty for some models
	CompletionTokensDetails *UsageCompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	ServiceTier             string                        `json:"service_tier,omitempty"`
	SystemFingerprint       string                        `json:"system_fingerprint,omitempty"`
	// ServiceTierUnverified is server-only settlement evidence: the provider
	// returned a receipt whose actual service tier could not be read (for
	// example an envelope too large or malformed for the raw-receipt observer),
	// or merged receipts that disagree. A tariff restricted to particular tiers
	// must then treat the receipt as unpriced instead of assuming Standard.
	ServiceTierUnverified bool `json:"-"`
	// Speed and InferenceGeo are Anthropic's reported inference speed ("fast")
	// and processing location ("us"). Both change the price of every token
	// category, and a workspace default can apply them without any request
	// field, so settlement reads the receipt. They are settlement inputs only.
	Speed        string `json:"-"`
	InferenceGeo string `json:"-"`
	// SettlementReceipts, when set, partitions every billed token of the request
	// by the model, speed and location that processed it, and settlement prices
	// these parts instead of the counters below. The counters stay what the
	// provider reported for the answer, so clients never see work of other
	// models merged into them. Treat the slice as immutable once assigned.
	SettlementReceipts []UsageReceipt `json:"-"`

	// Answering states which other models can have done the work, nil when only the
	// requested one can. Settlement then charges the price that applies.
	Answering *AnsweringModels `json:"-"`

	// -------------------------------------
	// Custom fields
	// -------------------------------------
	// ToolsCost is the cost of using tools, in quota.
	ToolsCost int64 `json:"tools_cost,omitempty"`

	// Cache write token details (Anthropic Claude prompt caching)
	// These fields capture how many input tokens were charged as cache creation writes.
	// They are optional and only set when providers return such details.
	CacheWriteTokens   int `json:"cache_write_tokens,omitempty"`
	CacheWrite5mTokens int `json:"cache_write_5m_tokens,omitempty"`
	CacheWrite1hTokens int `json:"cache_write_1h_tokens,omitempty"`
	// CacheWrite12hTokens is an observed paid OpenAI retention class, not a
	// legacy 5m/30m or Anthropic 1h write. Pricing must explicitly handle it.
	CacheWrite12hTokens int `json:"cache_write_12h_tokens,omitempty"`

	// UpstreamCostUSD is the charge the provider reported for this request in
	// USD (for example OpenRouter's usage.cost). It is a settlement input only:
	// it is never serialized (the operator's provider cost must not reach
	// clients), and settlement honors it only for adaptors that implement
	// adaptor.ReportedCostBillingPolicy.
	UpstreamCostUSD float64 `json:"-"`
	// UnreportedCostQuota is the quota owed for work that UpstreamCostUSD does not
	// include: tools the gateway ran, and tool rounds whose cost the provider did
	// not report. A charge based on the reported cost adds it.
	UnreportedCostQuota int64 `json:"-"`
}

// NormalizeCachedTokens promotes top-level and DeepSeek provider-specific cache-hit
// counts into PromptTokensDetails.CachedTokens, the single location quota billing reads.
//
// It is a no-op when neither source has a cache-hit count, and it never overwrites
// a nested count that an upstream provider already populated (such providers are
// authoritative). After promotion, provider-specific fields are cleared so
// OpenAI-shaped responses expose only the standard prompt_tokens_details.cached_tokens field.
func (u *Usage) NormalizeCachedTokens() {
	if u == nil {
		return
	}

	cachedTokens := u.CachedTokens
	if u.PromptCacheHitTokens > 0 {
		if cachedTokens == 0 {
			cachedTokens = u.PromptCacheHitTokens
		}
		u.PromptCacheHitTokens = 0
	}
	u.PromptCacheMissTokens = 0
	if cachedTokens <= 0 {
		return
	}
	if u.PromptTokensDetails == nil {
		u.PromptTokensDetails = &UsagePromptTokensDetails{}
	}
	if u.PromptTokensDetails.CachedTokens == 0 {
		u.PromptTokensDetails.CachedTokens = cachedTokens
	}
	u.CachedTokens = 0
}

// NormalizeCacheWriteTokens translates overlapping OpenAI Responses aggregate
// and per-lifetime cache-write receipts to distinct settlement buckets. Legacy
// top-level-only providers retain their historical additive bucket semantics.
// The gateway does not yet price 12h writes: the distinct 12h bucket must
// trigger conservative unpriced-use settlement rather than a 30m charge.
func (u *Usage) NormalizeCacheWriteTokens() {
	if u == nil {
		return
	}

	if details := u.PromptTokensDetails; details != nil &&
		(details.CacheWriteTokens > 0 || details.CacheWriteTokensDetails != nil) {
		total := max(0, u.CacheWriteTokens, details.CacheWriteTokens)
		if ttl := details.CacheWriteTokensDetails; ttl != nil {
			// Per-TTL counters partition the aggregate. Never include 12h
			// writes in the ordinary 30m bucket, even if the receipt also
			// supplies an aggregate alias for the same tokens.
			writes12h := max(0, ttl.TTL12hTokens)
			u.CacheWrite12hTokens = max(u.CacheWrite12hTokens, writes12h)
			total = max(0, ttl.TTL30mTokens, total-writes12h)
		}
		u.CacheWrite5mTokens = max(u.CacheWrite5mTokens, total)
		u.CacheWriteTokens = 0
		return
	}
	if u.CacheWriteTokens <= 0 {
		return
	}
	u.CacheWrite5mTokens += u.CacheWriteTokens
	u.CacheWriteTokens = 0
}

// ErrorType enumerates the standardized error categories we expose to clients.
// Keeping them centralized avoids magic strings across the codebase.
type ErrorType string

const (
	// ErrorTypeUnknown is the default zero value when no error type is provided by upstream.
	ErrorTypeUnknown ErrorType = ""
	// ErrorTypeUpstream indicates the upstream provider returned an unexpected payload.
	ErrorTypeUpstream ErrorType = "upstream_error"
	// ErrorTypeInternal represents failures originating inside one-api infrastructure.
	ErrorTypeInternal ErrorType = "internal_error"
	// ErrorTypeServer indicates a generic 5xx-style server failure surfaced to clients.
	ErrorTypeServer ErrorType = "server_error"
	// ErrorTypeOneAPI is used for validation errors raised by one-api before contacting upstream.
	ErrorTypeOneAPI ErrorType = "one_api_error"
	// ErrorTypeInvalidRequest signals that the caller's request payload is malformed.
	ErrorTypeInvalidRequest ErrorType = "invalid_request_error"
	// ErrorTypeAuthentication covers invalid credentials or authentication failures.
	ErrorTypeAuthentication ErrorType = "authentication_error"
	// ErrorTypePermission is returned when the token lacks permission for the requested action.
	ErrorTypePermission ErrorType = "permission_error"
	// ErrorTypeInsufficientQuota indicates the account has run out of quota or credit.
	ErrorTypeInsufficientQuota ErrorType = "insufficient_quota"
	// ErrorTypeForbidden captures policy violations or organization restrictions from providers.
	ErrorTypeForbidden ErrorType = "forbidden"
	// ErrorTypeRateLimit denotes rate limiting responses (typically HTTP 429).
	ErrorTypeRateLimit ErrorType = "rate_limit_error"
	// ErrorTypeNotFound maps to missing resources such as jobs or files.
	ErrorTypeNotFound ErrorType = "not_found_error"
	// ErrorTypeTest is reserved for synthetic failures inside tests.
	ErrorTypeTest ErrorType = "test_error"
	// ErrorTypeAli represents errors emitted by Aliyun DashScope endpoints.
	ErrorTypeAli ErrorType = "ali_error"
	// ErrorTypeBaidu represents errors returned by Baidu Wenxin endpoints.
	ErrorTypeBaidu ErrorType = "baidu_error"
	// ErrorTypeZhipu represents errors returned by Zhipu/ChatGLM providers.
	ErrorTypeZhipu ErrorType = "zhipu_error"
	// ErrorTypeOllama represents errors returned by local Ollama runtimes.
	ErrorTypeOllama ErrorType = "ollama_error"
	// ErrorTypeGemini represents errors returned by Google Gemini APIs.
	ErrorTypeGemini ErrorType = "gemini_error"
)

// Error is the OpenAI-style error object relayed to clients. Decoding it from
// JSON is tolerant and marks it as provider-sourced; see UnmarshalJSON in
// error_json.go.
type Error struct {
	Message string    `json:"message"`
	Type    ErrorType `json:"type"`
	Param   string    `json:"param"`
	Code    any       `json:"code"`
	// MessageContainsRawBody identifies a Message that embeds a complete raw
	// provider body, for explicit application log redaction; API JSON stays
	// unchanged. The relay's upstream error handler no longer produces such
	// messages (it describes unrecognized bodies generically), so the flag is a
	// safety net for any remaining producer.
	MessageContainsRawBody bool `json:"-"`
	// FromUpstream records that the failure was produced by, or copied from, the
	// upstream provider (its response body, status or transport) rather than by
	// one-api itself. Every Error decoded from JSON is marked (see UnmarshalJSON),
	// because wire bytes never originate in this process; adaptors set it when
	// they build an Error from provider fields (see NewUpstreamError). It is
	// omitted from JSON, so a provider can neither set nor clear it. See
	// IsOneAPIError.
	FromUpstream bool `json:"-"`
	// RawError preserves the original upstream or internal error for diagnostics.
	// Omitted from JSON to avoid leaking provider internals.
	RawError error `json:"-"`
}

// IsOneAPIError reports whether one-api itself produced e with ErrorTypeOneAPI.
// A provider body that carries "one_api_error" (for example another one-api
// instance behind a channel) describes that provider, not this gateway, so every
// classifier that exempts one-api's own errors from retry, ability suspension,
// channel health or delivery attribution must use this instead of comparing Type.
// Provenance survives only while the Error value is copied whole: code that
// rebuilds an Error field by field from a provider error must set FromUpstream.
//
// Returns:
//   - bool: true only for locally produced one_api_error values.
func (e Error) IsOneAPIError() bool {
	return e.Type == ErrorTypeOneAPI && !e.FromUpstream
}

// ErrorWithStatusCode is an Error with the HTTP status reported to the client.
// It has its own UnmarshalJSON (error_json.go) so that decoding keeps
// status_code instead of using the promoted Error.UnmarshalJSON.
type ErrorWithStatusCode struct {
	Error
	StatusCode int `json:"status_code"`
}

// UsageCacheWriteTokensDetails records mutually exclusive OpenAI Responses cache
// write lifetimes. The one-api quota meter currently supports the default 30m
// bucket; explicit 12h writes require a separate tariff and admission contract.
type UsageCacheWriteTokensDetails struct {
	TTL30mTokens int `json:"ttl_30m_tokens,omitempty"`
	TTL12hTokens int `json:"ttl_12h_tokens,omitempty"`
}

// UsagePromptTokensDetails contains details about the prompt tokens used in a request.
type UsagePromptTokensDetails struct {
	CachedTokensDetails     *UsageCachedTokensDetails     `json:"cached_tokens_details,omitempty"`
	CachedTokens            int                           `json:"cached_tokens"`
	CacheWriteTokens        int                           `json:"cache_write_tokens,omitempty"`
	CacheWriteTokensDetails *UsageCacheWriteTokensDetails `json:"cache_write_tokens_details,omitempty"`
	AudioTokens             int                           `json:"audio_tokens"`
	// TextTokens could be zero for pure text chats
	TextTokens     int     `json:"text_tokens"`
	ImageTokens    int     `json:"image_tokens"`
	VideoTokens    int     `json:"video_tokens,omitempty"`
	DocumentTokens int     `json:"document_tokens,omitempty"`
	ImageCount     int     `json:"image_count,omitempty"`
	AudioSeconds   float64 `json:"audio_seconds,omitempty"`
	VideoFrames    int     `json:"video_frames,omitempty"`
	DocumentPages  int     `json:"document_pages,omitempty"`
}

// UsageCompletionTokensDetails contains details about the completion tokens used in a request.
type UsageCompletionTokensDetails struct {
	ReasoningTokens          int `json:"reasoning_tokens"`
	AudioTokens              int `json:"audio_tokens"`
	AcceptedPredictionTokens int `json:"accepted_prediction_tokens"`
	RejectedPredictionTokens int `json:"rejected_prediction_tokens"`
	// TextTokens could be zero for pure text chats
	TextTokens int `json:"text_tokens"`
	// CachedTokens indicates the count of completion tokens served from cache
	CachedTokens int `json:"cached_tokens"`
}
