package controller

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/one-api/common/helper"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/tooling"
)

// quoteResponseTierAdmission prices a native Responses request whose cost depends on the
// whole request, because its rates depend on the context or its cache writes are metered
// (see promptCacheContract). Parameters: c and meta select the prices, request names the
// model, promptTokens is its counted input and prepared the exact provider body, or nil,
// which then replaces both. Returns: the allowance, whether this rule applies, and an
// error when the request has no reliable price.
func quoteResponseTierAdmission(c *gin.Context, meta *metalib.Meta, request *openai.ResponseAPIRequest, promptTokens int, prepared []byte) (int64, bool, error) {
	prices, provider := resolveAttemptPrices(c, meta, request.Model), resolvePricingAdaptor(meta)
	cfg, known := pricing.ResolveModelConfigRatioOnly(request.Model, prices.configs, provider, meta.StartTime)
	contract := promptCacheContractFor(meta, request.Model)
	if !known || (!contract.completeAdmission(cfg) && !xaiBetaIgnoresOutputLimit(meta, request)) {
		return 0, false, nil
	}
	quoted, payload := request, responsePayload(request, prepared)
	if len(prepared) > 0 {
		quoted = &openai.ResponseAPIRequest{}
		if err := json.Unmarshal(prepared, quoted); err != nil {
			return 0, true, errors.Wrap(err, "decode prepared Responses tier controls")
		}
		if quoted.Model != request.Model {
			return 0, true, errors.WithStack(errors.New("prepared Responses pricing model differs from admitted model"))
		}
		promptTokens = getResponseAPIPromptTokens(gmw.Ctx(c), quoted)
	}
	maxOutput := 0
	if quoted.MaxOutputTokens != nil {
		maxOutput = *quoted.MaxOutputTokens
	}
	budget := promptTokens
	// The inherited context of a free group needs no allowance.
	if prices.groupRatio != 0 {
		var err error
		if budget, err = responseTierAdmissionPromptBudget(quoted, budget, prices.configs, provider, meta.StartTime); err != nil {
			return 0, true, errors.Wrap(err, "budget provider-resolved Responses input")
		}
		if budget, err = responseContinuationTierPrompt(c, meta, quoted, budget); err != nil {
			return 0, true, errors.Wrap(err, "budget owned Responses continuation")
		}
	}
	ignoresCap := xaiBetaIgnoresOutputLimit(meta, quoted)
	if ignoresCap {
		// The beta provider may exceed a requested output cap when it resolves
		// files or runs a hosted tool. Use its documented context window as
		// the conservative token allowance, not the ignored client cap.
		// This is not a provider-side spending cap: hosted calls and cumulative
		// rounds are settled using the existing actual usage receipts.
		effective, _ := pricing.ResolveModelConfig(quoted.Model, prices.configs, provider, meta.StartTime)
		upstream, _ := pricing.ResolveModelMetadata(quoted.Model, provider, meta.StartTime)
		window := max(int(effective.ContextLength), int(upstream.ContextLength))
		if window <= 0 {
			return 0, true, errors.New("cannot price Grok 5 Beta uncapped tool or file output without a model context bound")
		}
		maxOutput = max(maxOutput, window)
		budget = max(budget, window)
	}
	cache, err := decideTierAdmissionCacheWrites(meta, quoted.Model, payload)
	if err != nil {
		return 0, true, errors.Wrap(err, "inspect prepared Responses cache controls")
	}
	input := prices.computeInput(meta, quoted.Model, &relaymodel.Usage{PromptTokens: budget})
	// An explicit flat operator tariff remains authoritative, but the
	// documented ignored-cap exception still needs its conservative allowance.
	options := contract.quoteOptionsForOutputAllowance(cache, 0, ignoresCap)
	quote, applies, err := quotautil.EstimateTierAdmission(input, maxOutput, 0, options)
	if err != nil {
		return 0, applies, errors.Wrap(err, "quote complete Responses tier allowance")
	}
	if background := quoted.Background != nil && *quoted.Background; maxOutput == 0 && !background {
		// A background response runs on after this request, so its output stays
		// bounded only by the model.
		tools := tooling.ConservativeDeepSeekToolQuota(c)
		recordOutputAdmission(c, &outputAdmission{payload: payload, requote: func(output int) int64 {
			tokens, _, quoteErr := quotautil.EstimateTierAdmission(input, output, 0, options)
			if quoteErr != nil {
				return -1
			}
			return helper.SaturatingAdd(tokens, tools)
		}})
	}
	meta.PromptTokens = promptTokens
	return quote, applies, nil
}

// responseTierAdmissionPromptBudget returns the input to reserve for request: estimated, or
// the model's context window when the provider resolves some input itself (a stored prompt
// template or a file), which cannot be counted here. Without a published window there is no
// bound, so such a request is refused. HTTP and WebSocket admission share the rule.
func responseTierAdmissionPromptBudget(request *openai.ResponseAPIRequest, estimated int, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (int, error) {
	if estimated < 0 {
		return 0, errors.New("invalid Responses tier prompt estimate")
	}
	if !responseTierHasOpaqueProviderInput(request) {
		return estimated, nil
	}
	effective, _ := pricing.ResolveModelConfig(request.Model, configs, provider, at)
	upstream, _ := pricing.ResolveModelMetadata(request.Model, provider, at)
	// A context override of the channel is an estimate and does not make the upstream
	// refuse a larger input.
	bound := max(int(effective.ContextLength), int(upstream.ContextLength))
	if bound <= 0 {
		return 0, errors.New("cannot safely price provider-resolved Responses input without a model context bound")
	}
	return max(estimated, bound), nil
}

// responseTierHasOpaqueProviderInput reports whether the provider expands some input of
// request itself, so that its token count does not follow from the request.
func responseTierHasOpaqueProviderInput(request *openai.ResponseAPIRequest) bool {
	return (request.Prompt != nil && strings.TrimSpace(request.Prompt.Id) != "") || responseTierContainsFileInput([]any(request.Input))
}

// responseTierContainsFileInput reports whether value, a part of a decoded input, holds an
// input_file item at any depth.
func responseTierContainsFileInput(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if responseTierContainsFileInput(item) {
				return true
			}
		}
	case map[string]any:
		if kind, _ := v["type"].(string); strings.EqualFold(kind, "input_file") {
			return true
		}
		for _, item := range v {
			if responseTierContainsFileInput(item) {
				return true
			}
		}
	case json.RawMessage:
		var decoded any
		if json.Unmarshal(v, &decoded) == nil {
			return responseTierContainsFileInput(decoded)
		}
	}
	return false
}
