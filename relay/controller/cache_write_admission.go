package controller

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// cacheWrites names the cache writes that a request permits the provider to bill
// at a premium over ordinary input: 1.25 times the input price for the
// five-minute lifetime and 2 times for one hour on Claude.
type cacheWrites struct {
	write5m, write1h bool
}

// cacheControlled is implemented by converted provider requests that state
// prompt-cache breakpoints.
type cacheControlled interface {
	// CacheControls returns every cache_control object of the request.
	CacheControls() []json.RawMessage
}

// any reports whether the request permits a premium cache write.
func (w cacheWrites) any() bool { return w.write5m || w.write1h }

// union returns the writes that either of w and other permits.
func (w cacheWrites) union(other cacheWrites) cacheWrites {
	return cacheWrites{write5m: w.write5m || other.write5m, write1h: w.write1h || other.write1h}
}

// flatPromptRate returns the input rate a flat quote must reserve for the writes.
// Parameters: input carries the tariff context and rate is the group-adjusted rate
// of the quote without them. Returns: rate itself for a request without cache
// controls, so its reservation does not change.
func (w cacheWrites) flatPromptRate(input quotautil.ComputeInput, rate float64) float64 {
	return quotautil.FlatAdmissionCacheWriteRate(input, rate, w.write5m, w.write1h)
}

// promptReceipt moves the prompt of an admission receipt to the costliest write
// bucket the request permits. receipt is returned unchanged without a write.
func (w cacheWrites) promptReceipt(receipt relaymodel.UsageReceipt) relaymodel.UsageReceipt {
	switch {
	case w.write1h:
		receipt.PromptTokens, receipt.CacheWrite1hTokens = 0, receipt.PromptTokens
	case w.write5m:
		receipt.PromptTokens, receipt.CacheWrite5mTokens = 0, receipt.PromptTokens
	}
	return receipt
}

// requestedCacheWrites returns the cache writes a flat quote must cover.
// Admission never refuses a control here, because the provider validates it: one
// that cannot be read counts as every write. Parameters: payload is the converted
// provider request, the chat request it is made from, or the raw provider body.
// Returns: no writes for a payload without cache controls.
func requestedCacheWrites(payload any) cacheWrites {
	var writes cacheWrites
	switch request := payload.(type) {
	case json.RawMessage:
		return rawCacheWrites(request)
	case []byte:
		return rawCacheWrites(request)
	case cacheControlled:
		for _, control := range request.CacheControls() {
			writes = writes.union(controlledCacheWrites(control))
		}
	case *relaymodel.GeneralOpenAIRequest:
		if request == nil {
			return writes
		}
		for _, message := range request.Messages {
			writes = writes.union(contentCacheWrites(message.Content))
			writes = writes.union(contentCacheWrites(message.ToolResultParts))
		}
		for _, tool := range request.Tools {
			writes = writes.union(controlledCacheWrites(tool.CacheControl))
		}
	}
	return writes
}

// contentCacheWrites returns the writes permitted by the controls inside one
// message content, which is a string, typed parts or decoded JSON parts.
func contentCacheWrites(content any) cacheWrites {
	var writes cacheWrites
	switch parts := content.(type) {
	case []relaymodel.MessageContent:
		for _, part := range parts {
			writes = writes.union(controlledCacheWrites(part.CacheControl))
		}
	case []any:
		var eligibility tierAdmissionCacheEligibility
		if err := tierAdmissionCacheWalk(parts, 0, &eligibility); err != nil {
			return cacheWrites{write5m: true, write1h: true}
		}
		writes = cacheWrites{write5m: eligibility.write5m, write1h: eligibility.write1h}
	}
	return writes
}

// rawCacheWrites returns the writes permitted by a raw provider body. The body is
// decoded only when it can name a cache control, also in escaped spelling.
func rawCacheWrites(body []byte) cacheWrites {
	if !bytes.Contains(body, []byte("cache_control")) && !bytes.Contains(body, []byte(`\u00`)) {
		return cacheWrites{}
	}
	write5m, write1h, err := tierAdmissionCacheWrites(json.RawMessage(body))
	if err != nil {
		return cacheWrites{write5m: true, write1h: true}
	}
	return cacheWrites{write5m: write5m, write1h: write1h}
}

// controlledCacheWrites returns the writes permitted by one cache_control object.
// control may be empty or null, which permits none; a lifetime the gateway does
// not know counts as every write.
func controlledCacheWrites(control json.RawMessage) cacheWrites {
	if len(control) == 0 || bytes.Equal(control, []byte("null")) {
		return cacheWrites{}
	}
	var fields struct {
		TTL *string `json:"ttl"`
	}
	if err := json.Unmarshal(control, &fields); err != nil {
		return cacheWrites{write5m: true, write1h: true}
	}
	switch {
	case fields.TTL == nil || *fields.TTL == "" || *fields.TTL == "5m":
		return cacheWrites{write5m: true}
	case *fields.TTL == "1h":
		return cacheWrites{write1h: true}
	default:
		return cacheWrites{write5m: true, write1h: true}
	}
}

// claudeRequestedCacheWrites is requestedCacheWrites for a Claude Messages
// request. Parameters: c holds the converted request or the inbound body, which a
// native upstream receives, and request is the prepared Claude request. Returns:
// the writes, or a wrapped error when the body cannot be read.
func claudeRequestedCacheWrites(c *gin.Context, request *ClaudeMessagesRequest) (cacheWrites, error) {
	if !c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		return requestedCacheWrites(tierAdmissionPreparedPayload(c, request)), nil
	}
	raw, err := common.GetRequestBody(c)
	if err != nil {
		return cacheWrites{}, errors.Wrap(err, "read native Claude admission body")
	}
	return rawCacheWrites(raw), nil
}

// usageCacheWrites returns the writes that an admission usage already declares,
// see loweredProcessingUsage. usage may be nil.
func usageCacheWrites(usage *relaymodel.Usage) cacheWrites {
	if usage == nil {
		return cacheWrites{}
	}
	return cacheWrites{write5m: usage.CacheWrite5mTokens > 0, write1h: usage.CacheWrite1hTokens > 0}
}
