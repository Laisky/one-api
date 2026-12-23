package controller

import (
	"context"
	"net/http"

	"github.com/Laisky/one-api/relay/adaptor/jina"
	"github.com/Laisky/one-api/relay/channeltype"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/billing"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// preConsumeClaudeMessagesQuota reserves quota for a Claude Messages request.
// Jina requests reject unbounded tool calls and reserve their complete prepared
// allowance; every other paid request also reserves its complete quote.
func preConsumeClaudeMessagesQuota(c *gin.Context, request *ClaudeMessagesRequest, promptTokens int, ratio float64, completionRatio float64, meta *metalib.Meta) (int64, *relaymodel.ErrorWithStatusCode) {
	recordOutputAdmission(c, nil)
	if meta.ChannelType == channeltype.Jina {
		if len(request.Tools) > 0 {
			return 0, openai.ErrorWrapper(errors.New("Jina OCR tool calls have no bounded billing contract"), "unbounded_jina_request", http.StatusBadRequest)
		}
		converted, err := (&jina.Adaptor{}).ConvertClaudeRequest(c, request)
		if err != nil {
			return 0, openai.ErrorWrapper(err, "invalid_jina_request", http.StatusBadRequest)
		}
		chat, ok := converted.(*relaymodel.GeneralOpenAIRequest)
		if !ok {
			return 0, openai.ErrorWrapper(errors.New("invalid Jina OCR conversion"), "invalid_jina_request", http.StatusBadRequest)
		}
		promptUsage, apiErr := prepareJinaBudget(c, meta, chat)
		if apiErr != nil {
			return 0, apiErr
		}
		meta.PromptTokens = promptUsage.PromptTokens
		return preConsumeJinaQuota(c, meta)
	}
	recordOutputAdmission(c, &outputAdmission{payload: request, capped: request.MaxTokens > 0})
	baseQuota, apiErr := quoteClaudeMessages(c, request, promptTokens, ratio, completionRatio, meta)
	// The allowance for Anthropic's own fallbacks already prices each of their models.
	if apiErr == nil && meta.ModelChoice != nil && (!c.GetBool(ctxkey.ClaudeDirectPassthrough) || meta.ModelChoice.Fields["models"] != nil) {
		group := c.GetFloat64(ctxkey.ChannelRatio)
		baseQuota, _ = dearestChoiceQuote(c, meta, baseQuota, func(name string, modelRatio, outputRatio float64) (int64, error) {
			other := *request
			other.Model = name
			quote, refusal := quoteClaudeMessages(c, &other, promptTokens, modelRatio*group, outputRatio, meta)
			if refusal != nil {
				apiErr = refusal
			}
			return quote, nil
		})
	}
	if apiErr != nil {
		return 0, apiErr
	}
	if ratio != 0 && baseQuota <= 0 {
		baseQuota = 1
	}
	// Admitted paid server tools reserve their bounded allowance with the tokens.
	baseQuota = withClaudeToolAllowance(c, baseQuota)

	return reservePaidRequestQuota(c, meta, baseQuota, "claude_messages_preconsume")
}

// quoteClaudeMessages prices the token allowance of a Claude Messages request, with the
// work it may have done on fallback and advisor models. Parameters: c holds the prepared
// request, request names the priced model, promptTokens is the counted input, ratio is the
// model's input rate with the group's ratio, completionRatio scales it for output, and
// meta selects the channel's prices. Returns: the quote, or a client error when the
// request cannot be priced.
func quoteClaudeMessages(c *gin.Context, request *ClaudeMessagesRequest, promptTokens int, ratio, completionRatio float64, meta *metalib.Meta) (int64, *relaymodel.ErrorWithStatusCode) {
	refuse := func(err error) (int64, *relaymodel.ErrorWithStatusCode) {
		return 0, openai.ErrorWrapper(err, "invalid_claude_quota_quote", http.StatusBadRequest)
	}
	quote, err := checkedClaudeQuotaEstimate(promptTokens, request.MaxTokens, ratio, completionRatio)
	if err != nil {
		return refuse(err)
	}
	requested, err := claudeRequestedInference(c, meta, request.Model)
	if err != nil {
		return refuse(err)
	}
	input := channelTariff(c, meta, request.Model)
	input.Usage = &relaymodel.Usage{PromptTokens: promptTokens, Speed: requested.Speed, InferenceGeo: requested.InferenceGeo}
	measured := measuredGooglePrompt(c, meta, promptTokens)
	cfg, _ := pricing.ResolveModelConfigRatioOnly(request.Model, input.ChannelModelConfigs, input.PricingAdaptor, meta.StartTime)
	contract := promptCacheContractFor(meta, request.Model)
	complete := contract.completeAdmission(cfg)
	if complete {
		payload, err := claudeAdmissionPayload(c, request)
		if err != nil {
			return refuse(err)
		}
		cache, err := decideTierAdmissionCacheWrites(meta, request.Model, payload)
		if refusal, ok := unbillableRequestControlError(err); ok {
			return 0, refusal
		}
		if err != nil {
			return refuse(err)
		}
		if measured != nil {
			input.Usage = measured
		}
		tierQuote, applies, err := quotautil.EstimateTierAdmission(input, request.MaxTokens, 0, contract.quoteOptions(cache, 0))
		if complete = applies; applies {
			if err != nil {
				return refuse(err)
			}
			quote = tierQuote
		}
	}
	writes, err := claudeRequestedCacheWrites(c, request)
	if err != nil {
		return refuse(err)
	}
	if !complete {
		if writes.any() {
			if quote, err = checkedFlatQuotaEstimate(promptTokens, request.MaxTokens, ratio, writes.flatPromptRate(input, ratio), completionRatio); err != nil {
				return refuse(err)
			}
		}
		quote = scaleProcessingQuote(quote, quotautil.ProcessingAdmissionFactor(input))
	}
	if measured != nil && len(cfg.Tiers) == 0 {
		media := input
		media.Usage = measured
		quote = helper.SaturatingAdd(quote, quotautil.AdmissionAudioQuota(media, request.MaxTokens))
	}
	stream := request.Stream != nil && *request.Stream
	return helper.SaturatingAdd(quote, claudeSecondaryInferenceQuota(input, requested, writes, promptTokens, request.MaxTokens, stream)), nil
}

// postConsumeClaudeMessagesQuota calculates and records the final charge of a Claude
// Messages request. Missing, zero, or estimated usage retains the reservation and the
// charges of the rounds; Jina usage uses exact settlement pricing. Parameters: ctx comes
// from detachForBilling, usage is the receipt, meta and request are the attempt,
// preConsumedQuota is its reservation, incrementalCharged what the rounds held on top and
// prices are those of the request's model. Returns: the total quota of the request.
func postConsumeClaudeMessagesQuota(ctx context.Context, usage *relaymodel.Usage, meta *metalib.Meta, request *ClaudeMessagesRequest, preConsumedQuota, incrementalCharged int64, prices attemptPrices) int64 {
	reservation := preConsumedQuota + incrementalCharged
	unmeasured := settleUnmeasuredOutput(ctx, meta, request.Model, prices.configs, usage, reservation)
	if usage = unmeasured.usage; usage == nil {
		usage = &relaymodel.Usage{BillingEstimateReason: "missing_usage_retained_reservation"}
	}

	computeResult := quotautil.Compute(prices.computeInput(meta, request.Model, usage))
	retainUnpricedUsage(ctx, usage, computeResult)

	quota := exactJinaUsageQuota(ctx, meta, usage, computeResult.TotalQuota, reservation,
		computeResult.UsedModelRatio, computeResult.UsedCompletionRatio, prices.groupRatio, nil)
	if !hasBillableUsage(usage) {
		quota = reservation
		usage.BillingEstimateReason = lostUsageReason
	}
	if usage.BillingEstimateReason != "" {
		quota = max(quota, reservation)
	}

	metadata := reportedCostFloorMetadata(billingEstimateMetadata(model.AppendCacheWriteTokensMetadata(nil, usage.CacheWrite5mTokens, usage.CacheWrite1hTokens), usage.BillingEstimateReason), usage, computeResult)

	quotaDelta := quota - reservation
	billingID := billingIdentityFromContext(ctx)
	metadata = unmeasured.label(toolEstimateMetadata(metadata, billingID.toolSummary))
	// Claude-semantics usage reports non-cached input as PromptTokens and cached
	// tokens separately, so they are summed for the total prompt. OpenAI-style
	// usage from converted upstreams already includes the cached prefix in
	// PromptTokens and must not count it twice.
	logPromptTokens := computeResult.PromptTokens
	if !usage.PromptIncludesCacheBuckets(request.Model) {
		logPromptTokens += computeResult.CachedPromptTokens
	}

	billing.PostConsumeQuotaDetailed(billing.QuotaConsumeDetail{
		Ctx:                ctx,
		TokenId:            meta.TokenId,
		QuotaDelta:         quotaDelta,
		TotalQuota:         quota,
		UserId:             meta.UserId,
		UserUUID:           meta.UserUUID,
		ChannelId:          meta.ChannelId,
		ChannelUUID:        meta.ChannelUUID,
		PromptTokens:       logPromptTokens,
		CompletionTokens:   computeResult.CompletionTokens,
		ModelRatio:         computeResult.UsedModelRatio,
		GroupRatio:         prices.groupRatio,
		OriginModelName:    meta.OriginModelName,
		ModelName:          request.Model,
		TokenUUID:          meta.TokenUUID,
		TokenName:          meta.TokenName,
		IsStream:           meta.IsStream,
		StartTime:          meta.StartTime,
		SystemPromptReset:  false,
		CompletionRatio:    computeResult.UsedCompletionRatio,
		ToolsCost:          usage.ToolsCost,
		CachedPromptTokens: computeResult.CachedPromptTokens,
		CacheWrite5mTokens: usage.CacheWrite5mTokens,
		CacheWrite1hTokens: usage.CacheWrite1hTokens,
		Metadata:           metadata,
		RequestId:          billingID.requestID,
		TraceId:            billingID.traceID,
		ProvisionalLogId:   billingID.provisionalLogID,
		UserAPIFormat:      resolveMetaUserAPIFormat(meta),
		UpstreamAPIFormat:  apitype.String(meta.APIType),
		UpstreamEndpoint:   meta.UpstreamRequestURL,
	})

	gmw.GetLogger(ctx).Debug("Claude Messages quota",
		zap.Int64("pre_consumed", preConsumedQuota),
		zap.Int64("actual", quota),
		zap.Int64("difference", quotaDelta),
	)
	return quota
}
