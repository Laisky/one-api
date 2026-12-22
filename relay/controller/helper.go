package controller

import (
	"cmp"
	"context"
	"math"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	vertexaiadaptor "github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/constant/role"
	"github.com/Laisky/one-api/relay/controller/validator"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/tooling"
)

func getAndValidateTextRequest(c *gin.Context, relayMode int) (*relaymodel.GeneralOpenAIRequest, error) {
	// Check for unknown parameters first
	requestBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get request body")
	}

	// Validate for unknown parameters requests
	if err = validator.ValidateUnknownParametersWithContext(c, requestBody); err != nil {
		return nil, errors.Wrap(err, "unknown parameter validation failed")
	}

	textRequest := &relaymodel.GeneralOpenAIRequest{}
	err = common.UnmarshalBodyReusable(c, textRequest)
	if err != nil {
		return nil, errors.Wrap(err, "failed to unmarshal request body")
	}
	if relayMode == relaymode.Moderations && textRequest.Model == "" {
		textRequest.Model = "text-moderation-latest"
	}
	if relayMode == relaymode.Embeddings && textRequest.Model == "" {
		textRequest.Model = c.Param("model")
	}
	err = validator.ValidateTextRequest(textRequest, relayMode)
	if err != nil {
		return nil, errors.Wrap(err, "text request validation failed")
	}
	return textRequest, nil
}

// For Realtime websocket sessions, upgrade and proxy immediately.
// This keeps the rest of the text pipeline unchanged for other modes.
func maybeHandleRealtime(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	m := meta.GetByContext(c)
	if m.Mode == relaymode.Realtime && m.ChannelType == channeltype.OpenAI {
		if bizErr, _ := openai.RealtimeHandler(c, m); bizErr != nil {
			return bizErr
		}
		return nil
	}
	return nil
}

// getPromptTokens estimates the prompt tokens of a relay request for its mode.
// Parameters: ctx carries the request logger, textRequest is the parsed request
// and relayMode selects which fields form the prompt. Chat requests count every
// provider-visible prompt field, including tool and response schemas (see
// chatPromptTokens). It returns the estimate, or 0 for an unhandled mode.
func getPromptTokens(ctx context.Context, textRequest *relaymodel.GeneralOpenAIRequest, relayMode int) int {
	switch relayMode {
	case relaymode.ChatCompletions:
		actualModel := textRequest.Model
		// video request
		if strings.HasPrefix(actualModel, "veo-") {
			return ratio.TokensPerSec * 8
		}

		// text request
		return chatPromptTokens(ctx, textRequest, textRequest.Model)
	case relaymode.Completions:
		return openai.CountTokenInput(textRequest.Prompt, textRequest.Model)
	case relaymode.Moderations:
		return openai.CountTokenInput(textRequest.Input, textRequest.Model)
	case relaymode.Embeddings:
		// Use ParseInput to properly handle both string and array inputs
		inputs := textRequest.ParseInput()
		totalTokens := 0
		for _, input := range inputs {
			totalTokens += openai.CountTokenText(input, textRequest.Model)
		}
		return totalTokens
	case relaymode.Edits:
		return openai.CountTokenInput(textRequest.Instruction, textRequest.Model)
	default:
		// Log error for unhandled relay modes that should have billing
		gmw.GetLogger(ctx).Error("getPromptTokens: unhandled relay mode without billing logic",
			zap.Int("relay_mode", relayMode),
			zap.String("model", textRequest.Model))
	}

	return 0
}

// getPreConsumedQuota prices flat Chat admission. ratio pays for the original
// extra prompt buffer and output scale; promptRate prices the estimated input
// itself. It preserves legacy rounding unless the cache-read premium applies.
func getPreConsumedQuota(textRequest *relaymodel.GeneralOpenAIRequest, promptTokens int, ratio, promptRate, completionRatio float64) int64 {
	promptQuota := float64(config.PreConsumedQuota+int64(promptTokens)) * ratio
	completionQuota := 0.0
	// Prefer max_completion_tokens; fall back to deprecated max_tokens
	if textRequest.MaxCompletionTokens != nil && *textRequest.MaxCompletionTokens > 0 {
		completionQuota = float64(*textRequest.MaxCompletionTokens) * ratio * completionRatio
	} else if textRequest.MaxTokens != 0 {
		completionQuota = float64(textRequest.MaxTokens) * ratio * completionRatio
	}

	if promptTokens > 0 && promptRate > ratio {
		// The buffer is still a normal-rate allowance, not actual cacheable input.
		promptQuota = float64(config.PreConsumedQuota)*ratio + float64(promptTokens)*promptRate
		return roundFlatCacheAdmissionCost(promptQuota + completionQuota)
	}
	return int64(promptQuota + completionQuota)
}

// roundFlatCacheAdmissionCost rounds a premium hold up like usage settlement.
// A negative result means the quote cannot be safely represented as quota.
func roundFlatCacheAdmissionCost(cost float64) int64 {
	rounded := math.Ceil(cost)
	if math.IsNaN(rounded) || rounded < 0 || rounded >= float64(math.MaxInt64) {
		return -1
	}
	return int64(rounded)
}

// estimatePromptUsage computes the prompt-side usage used for quota reservation.
// For Jina, it also validates and stores the request's conservative billing
// budget. It returns an API error when a safe estimate cannot be produced.
func estimatePromptUsage(c *gin.Context, meta *meta.Meta, textRequest *relaymodel.GeneralOpenAIRequest) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	meta.RequestAudio = textRequest.RequestedAudio()
	if meta.ChannelType == channeltype.Jina {
		return prepareJinaBudget(c, meta, textRequest)
	}
	if meta.Mode == relaymode.Embeddings {
		return estimateEmbeddingPromptUsage(c, meta, textRequest)
	}

	if usage, handled, failure := estimateNativeGooglePromptUsage(c, meta, textRequest); handled {
		return usage, failure
	}
	promptTokens, failure := chatAdmissionPromptTokens(c, meta, textRequest)
	if failure != nil {
		return nil, failure
	}
	if meta.RequestAudio.Input {
		meta.RequestAudio.InputTokens = openai.CountMessageAudioTokens(gmw.Ctx(c), textRequest.Messages, textRequest.Model)
		tariff, _ := pricing.ResolveAudioPricing(textRequest.Model, getChannelModelConfigs(c), resolvePricingAdaptor(meta), meta.StartTime)
		if pricing.AudioSecondPrice(tariff) > 0 {
			seconds, complete := openai.MeasureRecordings(gmw.Ctx(c), textRequest.InputRecordings())
			meta.RequestAudio.InputSeconds, meta.RequestAudio.DurationUnknown = seconds, !complete
		}
	}
	return &relaymodel.Usage{
		PromptTokens: promptTokens,
		TotalTokens:  promptTokens,
	}, nil
}

// estimateEmbeddingPromptUsage computes preflight embedding usage, preferring Google countTokens for Gemini-backed channels.
// Parameters: c is the current request context, meta contains routing information, and textRequest is the validated embeddings payload.
// Returns: the prompt usage snapshot or an API error when a safe estimate cannot be produced.
// Non-text inputs the provider does not count before dispatch reserve a bounded
// per-item allowance (quotautil.EmbeddingAdmissionUsage) priced by the same
// modality rule as settlement; the items are also recorded for settlement.
func estimateEmbeddingPromptUsage(c *gin.Context, meta *meta.Meta, textRequest *relaymodel.GeneralOpenAIRequest) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	var (
		usage  *relaymodel.Usage
		bizErr *relaymodel.ErrorWithStatusCode
	)
	measured := meta.APIType == apitype.Gemini || meta.APIType == apitype.VertexAI
	summary, err := summarizeEmbeddingInput(textRequest.Input, textRequest.Model, !measured)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "invalid_embedding_input", http.StatusBadRequest)
	}

	switch meta.APIType {
	case apitype.Gemini:
		usage, _, bizErr = gemini.EstimateEmbeddingPromptUsage(c, meta, textRequest)
	case apitype.VertexAI:
		usage, _, bizErr = vertexaiadaptor.EstimateGeminiEmbeddingPromptUsage(c, meta, textRequest)
	default:
		promptTokens := getPromptTokens(gmw.Ctx(c), textRequest, meta.Mode)
		usage = quotautil.EmbeddingAdmissionUsage(promptTokens+summary.textTokens, &summary.media)
	}
	if bizErr != nil {
		return nil, bizErr
	}
	if measured && usage != nil && usage.PromptTokensDetails != nil {
		c.Set(ctxkey.EmbeddingPromptTokensDetails, usage.PromptTokensDetails)
	}
	if usage != nil && usage.EmbeddingMedia == nil && !summary.media.Empty() {
		media := summary.media
		media.Measured = measured
		usage.EmbeddingMedia = &media
	}
	storeEmbeddingInputMedia(c, &summary.media)
	return usage, nil
}

// estimatePreConsumedQuota derives the quota reservation amount before dispatching the upstream request.
// Parameters: textRequest is the validated payload, promptUsage is the preflight prompt usage, pricing arguments resolve effective rates, and meta identifies the request mode.
// Returns: the quota amount to reserve before forwarding the request, or -1 when the request cannot be priced.
func estimatePreConsumedQuota(
	textRequest *relaymodel.GeneralOpenAIRequest,
	promptUsage *relaymodel.Usage,
	modelRatio float64,
	completionRatio float64,
	channelModelRatio map[string]float64,
	groupRatio float64,
	channelModelConfigs map[string]model.ModelConfigLocal,
	channelCompletionRatio map[string]float64,
	meta *meta.Meta,
	providerPayload ...any,
) int64 {
	quote, _, err := estimatePreConsumedQuotaWithCachePolicy(textRequest, promptUsage, modelRatio, completionRatio,
		channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta, providerPayload...)
	if err != nil {
		return -1
	}
	return quote
}

// estimatePreConsumedQuotaWithCachePolicy is estimatePreConsumedQuota that also
// returns the complete prompt-cache admission decision the dispatch must apply.
// Parameters match estimatePreConsumedQuota. Returns: the quote (-1 for an
// unpriceable request), the cache-write decision, and an admission refusal
// error that callers surface to the client.
func estimatePreConsumedQuotaWithCachePolicy(
	textRequest *relaymodel.GeneralOpenAIRequest,
	promptUsage *relaymodel.Usage,
	modelRatio float64,
	completionRatio float64,
	channelModelRatio map[string]float64,
	groupRatio float64,
	channelModelConfigs map[string]model.ModelConfigLocal,
	channelCompletionRatio map[string]float64,
	meta *meta.Meta,
	providerPayload ...any,
) (int64, promptCacheAdmission, error) {
	// A generation is priced once regardless of token estimates or receipts.
	// Admission rejects unresolved contracts before this estimate can authorize work.
	if meta != nil {
		provider := resolvePricingAdaptor(meta)
		base, known := pricing.ResolveModelConfig(textRequest.Model, nil, provider, meta.StartTime)
		if known && base.PricingProvenance != nil && base.PricingProvenance.Unit == relayadaptor.TariffUnitGeneration {
			result := quotautil.Compute(quotautil.ComputeInput{Usage: &relaymodel.Usage{},
				ModelName: textRequest.Model, GroupRatio: groupRatio, ChannelModelConfigs: channelModelConfigs,
				PricingAdaptor: provider, RequestTime: meta.StartTime,
				ServiceTier: meta.ServiceTier, ResidencyMultiplier: relayadaptor.ResidencyMultiplier(provider, meta)})
			return result.TotalQuota, promptCacheAdmission{}, nil
		}
	}
	promptTokens := 0
	if promptUsage != nil {
		promptTokens = promptUsage.PromptTokens
	}

	normalInputRate := modelRatio * groupRatio
	promptInputRate := normalInputRate
	processingFactor := 1.0
	var input quotautil.ComputeInput
	if meta != nil {
		provider := resolvePricingAdaptor(meta)
		input = quotautil.ComputeInput{
			Usage:                  promptUsage,
			ModelName:              textRequest.Model,
			ModelRatio:             modelRatio,
			ChannelModelRatio:      channelModelRatio,
			GroupRatio:             groupRatio,
			ChannelModelConfigs:    channelModelConfigs,
			ChannelCompletionRatio: channelCompletionRatio,
			PricingAdaptor:         provider,
			RequestTime:            meta.StartTime,
			ServiceTier:            meta.ServiceTier,
			ResidencyMultiplier:    relayadaptor.ResidencyMultiplier(provider, meta),
			RequestAudio:           meta.RequestAudio,
		}
		if meta.Mode == relaymode.Embeddings && promptUsage != nil {
			return quotautil.EstimateEmbeddingAdmission(input, config.PreConsumedQuota), promptCacheAdmission{}, nil
		}
		processingFactor = quotautil.ProcessingAdmissionFactor(input)
		cfg, _ := pricing.ResolveModelConfigRatioOnly(textRequest.Model, channelModelConfigs, provider, meta.StartTime)
		promptInputRate = quotautil.FlatAdmissionPromptRate(normalInputRate, groupRatio, cfg)
		contract := promptCacheContractFor(meta, textRequest.Model)
		if contract.completeAdmission(cfg) {
			maxOutput := textRequest.MaxTokens
			if textRequest.MaxCompletionTokens != nil && *textRequest.MaxCompletionTokens > 0 {
				maxOutput = *textRequest.MaxCompletionTokens
			}
			count := 1
			if textRequest.N != nil {
				count = *textRequest.N
			}
			payload := any(textRequest)
			if len(providerPayload) > 0 {
				payload = providerPayload[0]
			}
			cache, cacheErr := decideTierAdmissionCacheWrites(meta, textRequest.Model, payload)
			if cacheErr != nil {
				return -1, promptCacheAdmission{}, errors.Wrap(cacheErr, "inspect tiered chat cache controls")
			}
			quote, applies, err := quotautil.EstimateTierAdmission(input, maxOutput, config.PreConsumedQuota, contract.quoteOptions(cache, count))
			if applies {
				if err != nil {
					return -1, promptCacheAdmission{}, nil
				}
				return quote, cache, nil
			}
		}
	}
	payload := any(textRequest)
	if len(providerPayload) > 0 {
		payload = providerPayload[0]
	}
	promptInputRate = requestedCacheWrites(payload).union(usageCacheWrites(promptUsage)).flatPromptRate(input, promptInputRate)
	quote := getPreConsumedQuota(textRequest, promptTokens, normalInputRate, promptInputRate, completionRatio)
	if quote < 0 && promptInputRate > normalInputRate {
		return 0, promptCacheAdmission{}, errors.New("flat cache admission quote exceeds quota range")
	}
	quote = scaleProcessingQuote(quote, processingFactor)
	return saturatingQuotaAdd(quote, quotautil.AdmissionAudioQuota(input, chatOutputLimit(textRequest))), promptCacheAdmission{}, nil
}

// chatOutputLimit returns the output tokens that a Chat request permits over all of
// its choices. Parameter request is the validated request. Returns: the limit,
// saturating at the largest integer, or zero when the client states none.
func chatOutputLimit(request *relaymodel.GeneralOpenAIRequest) int {
	limit := request.MaxTokens
	if request.MaxCompletionTokens != nil && *request.MaxCompletionTokens > 0 {
		limit = *request.MaxCompletionTokens
	}
	if request.N == nil {
		return saturatingOutputLimit(limit, 1)
	}
	return saturatingOutputLimit(limit, *request.N)
}

// saturatingOutputLimit multiplies a per-choice output limit. Parameters: limit is
// the limit of one choice, zero for none, and count the choices, below one for the
// default of one. Returns: the product, saturating at the largest integer.
func saturatingOutputLimit(limit, count int) int {
	limit, count = max(limit, 0), max(count, 1)
	if limit > math.MaxInt/count {
		return math.MaxInt
	}
	return limit * count
}

// scaleProcessingQuote covers the requested processing in a quote computed from
// the standard token rates, rounding up. Parameters: quote is the flat quote
// (negative marks an unpriceable request and is kept) and factor comes from
// quota.ProcessingAdmissionFactor. Returns: the scaled quote, saturating at the
// largest representable quota.
func scaleProcessingQuote(quote int64, factor float64) int64 {
	if quote <= 0 || factor == 1 {
		return quote
	}
	scaled := math.Ceil(float64(quote) * factor)
	if scaled >= math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(scaled)
}

// preConsumeQuota reserves quota before the upstream request is sent. It returns
// the amount reserved or an API error for insufficient balance or an invalid Jina
// budget or pricing contract.
func preConsumeQuota(
	c *gin.Context,
	textRequest *relaymodel.GeneralOpenAIRequest,
	promptUsage *relaymodel.Usage,
	modelRatio float64,
	completionRatio float64,
	channelModelRatio map[string]float64,
	groupRatio float64,
	channelModelConfigs map[string]model.ModelConfigLocal,
	channelCompletionRatio map[string]float64,
	meta *meta.Meta,
) (int64, *relaymodel.ErrorWithStatusCode) {
	recordOutputAdmission(c, nil)
	if meta.ChannelType == channeltype.Jina {
		return preConsumeJinaQuota(c, meta)
	}
	pricedUsage, payload := convertedProcessingUsage(c, promptUsage), tierAdmissionPreparedPayload(c, textRequest)
	var requotes []func(output int) int64
	quoteAt := func(name string, inputRatio, outputRatio float64) (int64, error) {
		request := *textRequest
		request.Model = name
		requotes = append(requotes, func(output int) int64 {
			bounded := request
			bounded.MaxTokens, bounded.MaxCompletionTokens, bounded.N = output, nil, nil
			return estimatePreConsumedQuota(&bounded, pricedUsage, inputRatio, outputRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta, payload)
		})
		quote, _, err := estimatePreConsumedQuotaWithCachePolicy(&request, pricedUsage, inputRatio, outputRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta, payload)
		return quote, err
	}
	quote, cacheErr := quoteAt(textRequest.Model, modelRatio, completionRatio)
	if cacheErr == nil {
		quote, cacheErr = dearestChoiceQuote(c, meta, quote, quoteAt)
	}
	if cacheErr != nil {
		if apiErr, ok := unbillableRequestControlError(cacheErr); ok {
			return 0, apiErr
		}
		return 0, openai.ErrorWrapper(cacheErr, "invalid_request_quota", http.StatusBadRequest)
	}
	// Server tools the Responses fallback forwards (Claude web search)
	// reserve their bounded paid allowance alongside the token quote.
	tools := saturatingQuotaAdd(tooling.ConservativeDeepSeekToolQuota(c), c.GetInt64(ctxkey.ResponseFallbackToolAllowanceQuota))
	tools = saturatingQuotaAdd(tools, chatClaudeAdvisorQuota(c, textRequest, quotautil.ComputeInput{
		Usage: promptUsage, ModelName: textRequest.Model, ModelRatio: modelRatio, ChannelModelRatio: channelModelRatio,
		GroupRatio: groupRatio, ChannelModelConfigs: channelModelConfigs, ChannelCompletionRatio: channelCompletionRatio,
		PricingAdaptor: resolvePricingAdaptor(meta), RequestTime: meta.StartTime, ServiceTier: meta.ServiceTier,
		ResidencyMultiplier: relayadaptor.ResidencyMultiplier(resolvePricingAdaptor(meta), meta),
	}))
	if quote >= 0 {
		quote = saturatingQuotaAdd(quote, tools)
	}
	if meta.Mode == relaymode.ChatCompletions || meta.Mode == relaymode.Completions {
		admission := &outputAdmission{payload: textRequest}
		admission.capped = textRequest.MaxTokens > 0 || (textRequest.MaxCompletionTokens != nil && *textRequest.MaxCompletionTokens > 0)
		if !admission.capped {
			admission.requote = dearestRequote(requotes, tools)
		}
		recordOutputAdmission(c, admission)
	}
	return reservePaidRequestQuota(c, meta, quote, "chat_preconsume")
}

// postConsumeQuota computes and records the final chat-style request charge. It
// retains prior reservations for missing, zero, or explicitly estimated usage,
// accounts for incremental charges, and returns the total quota submitted for
// settlement.
func postConsumeQuota(ctx context.Context,
	usage *relaymodel.Usage,
	meta *meta.Meta,
	textRequest *relaymodel.GeneralOpenAIRequest,
	ratio float64,
	preConsumedQuota int64,
	incrementallyCharged int64,
	modelRatio float64,
	channelModelRatio map[string]float64,
	groupRatio float64,
	systemPromptReset bool,
	channelModelConfigs map[string]model.ModelConfigLocal,
	channelCompletionRatio map[string]float64) (quota int64) {
	// !! NO-USAGE / ZERO-USAGE GUARD !!
	//
	// An upstream that reports no usage must not make the request free, and must
	// not make it invisible either. Reconciling with zero usage yields
	// quotaDelta = 0 - preConsumedQuota, which refunds the estimate; returning
	// early skips settlement altogether and strands the provisional log row at
	// LogTypeProvisional, which every Logs-page query filters out — leaving a real
	// charge nobody can see. So settle at the pre-consumed estimate (a zero delta)
	// and fall through to the single settlement call below.
	reservation := preConsumedQuota + incrementallyCharged
	unmeasured := settleUnmeasuredOutput(ctx, meta, textRequest.Model, channelModelConfigs, usage, reservation)
	settledAtEstimate := false
	if usage == nil {
		fields := []zap.Field{zap.Int64("pre_consumed_quota", preConsumedQuota), zap.String("model", textRequest.Model)}
		if lg := gmw.GetLogger(ctx); meta.Mode == relaymode.Moderations {
			lg.Debug("a moderation answer states no usage; settling at the pre-consumed estimate", fields...)
		} else {
			lg.Error("post-billing received no usage; settling at the pre-consumed estimate", fields...)
		}
		usage = &relaymodel.Usage{}
		settledAtEstimate = true
	} else if !hasBillableUsage(usage) && preConsumedQuota > 0 {
		gmw.GetLogger(ctx).Warn("post-billing received zero usage; settling at the pre-consumed estimate",
			zap.Int64("pre_consumed_quota", preConsumedQuota),
			zap.String("model", textRequest.Model),
		)
		settledAtEstimate = true
	}
	if settledAtEstimate && unmeasured.hidden > 0 {
		usage, settledAtEstimate = unmeasured.usage, false
	}

	pricingAdaptor := resolvePricingAdaptor(meta)
	computeResult := quotautil.Compute(quotautil.ComputeInput{
		Usage:                  usage,
		ModelName:              textRequest.Model,
		ModelRatio:             modelRatio,
		ChannelModelRatio:      channelModelRatio,
		GroupRatio:             groupRatio,
		ChannelModelConfigs:    channelModelConfigs,
		ChannelCompletionRatio: channelCompletionRatio,
		PricingAdaptor:         pricingAdaptor,
		RequestTime:            meta.StartTime,
		ServiceTier:            meta.ServiceTier,
		ResidencyMultiplier:    relayadaptor.ResidencyMultiplier(pricingAdaptor, meta),
		RequestAudio:           meta.RequestAudio,
	})
	if retainUnpricedUsage(ctx, usage, computeResult) {
		unmeasured.retain(usage, meta, computeResult, reservation)
	}
	// An output media charge (applyOutputImageCharges) may already carry a reason.
	usage.BillingUpperBoundReason = cmp.Or(computeResult.UpperBoundReason, usage.BillingUpperBoundReason)

	quota = exactJinaUsageQuota(ctx, meta, usage, computeResult.TotalQuota, reservation,
		computeResult.UsedModelRatio, computeResult.UsedCompletionRatio, groupRatio,
		resolveJinaEmbeddingBlock(meta, textRequest.Model, channelModelConfigs))
	if !hasBillableUsage(usage) {
		quota = 0
	}
	if usage.BillingEstimateReason != "" {
		quota = max(quota, unmeasured.floor, usage.BillingEstimateQuotaFloor)
	}
	if settledAtEstimate {
		// Keep what was already debited, less an output limit that only the
		// reservation assumed: this charges nothing extra and refunds no work.
		quota = max(unmeasured.floor, usage.BillingEstimateQuotaFloor)
		if quota > 0 || meta.Mode != relaymode.Moderations {
			// A free moderation model costs nothing whatever its answer omits.
			usage.BillingEstimateReason = lostUsageReason
		}
	}

	quotaDelta := quota - preConsumedQuota - incrementallyCharged
	// Resolve request-scoped identifiers from the detached billing snapshot (or, for a
	// synchronous caller, from the embedded gin context). NEVER read them off a live
	// *gin.Context here: this runs inside a post-billing goroutine and gin recycles c
	// via sync.Pool once the handler returns.
	billingID := billingIdentityFromContext(ctx)
	requestId := billingID.requestID
	provisionalLogId := billingID.provisionalLogID
	traceId := billingID.traceID
	if meta.TokenId > 0 && meta.UserId > 0 && meta.ChannelId > 0 {
		toolSummary := billingID.toolSummary
		metadata := UpperBoundMetadata(reportedCostFloorMetadata(billingEstimateMetadata(model.AppendCacheWriteTokensMetadata(nil, usage.CacheWrite5mTokens, usage.CacheWrite1hTokens), usage.BillingEstimateReason), usage, computeResult), usage.BillingUpperBoundReason)
		metadata = unmeasured.label(toolEstimateMetadata(metadata, toolSummary))

		billing.PostConsumeQuotaDetailed(billing.QuotaConsumeDetail{
			Ctx:                ctx,
			TokenId:            meta.TokenId,
			QuotaDelta:         quotaDelta,
			TotalQuota:         quota,
			UserId:             meta.UserId,
			UserUUID:           meta.UserUUID,
			ChannelId:          meta.ChannelId,
			ChannelUUID:        meta.ChannelUUID,
			PromptTokens:       computeResult.PromptTokens,
			CompletionTokens:   computeResult.CompletionTokens,
			ModelRatio:         computeResult.UsedModelRatio,
			GroupRatio:         groupRatio,
			OriginModelName:    meta.OriginModelName,
			ModelName:          textRequest.Model,
			TokenUUID:          meta.TokenUUID,
			TokenName:          meta.TokenName,
			IsStream:           meta.IsStream,
			StartTime:          meta.StartTime,
			SystemPromptReset:  systemPromptReset,
			CompletionRatio:    computeResult.UsedCompletionRatio,
			ToolsCost:          usage.ToolsCost,
			CachedPromptTokens: computeResult.CachedPromptTokens,
			CacheWrite5mTokens: usage.CacheWrite5mTokens,
			CacheWrite1hTokens: usage.CacheWrite1hTokens,
			Metadata:           metadata,
			RequestId:          requestId,
			TraceId:            traceId,
			ProvisionalLogId:   provisionalLogId,
			UserAPIFormat:      resolveMetaUserAPIFormat(meta),
			UpstreamAPIFormat:  apitype.String(meta.APIType),
			UpstreamEndpoint:   meta.UpstreamRequestURL,
			ToolUsageSummary:   toolSummary,
		})
	} else {
		gmw.GetLogger(ctx).Error("meta information incomplete, cannot post consume quota",
			zap.Int("meta_token_id", meta.TokenId),
			zap.Int("meta_user_id", meta.UserId),
			zap.Int("meta_channel_id", meta.ChannelId),
			zap.String("request_id", requestId),
			zap.String("trace_id", traceId),
		)
	}

	return quota
}

// resolveMetaUserAPIFormat returns the API format the client actually used.
// A Responses client served through the Chat Completions fallback runs with
// meta.Mode switched to ChatCompletions, so the fallback flag takes precedence.
// Parameter m is the attempt metadata and may be nil. It returns the
// snake_case format name, or "" when unknown.
func resolveMetaUserAPIFormat(m *meta.Meta) string {
	if m == nil {
		return ""
	}
	if m.ResponseAPIFallback {
		return resolveUserAPIFormat(relaymode.ResponseAPI)
	}
	return resolveUserAPIFormat(m.Mode)
}

// resolveUserAPIFormat returns the snake_case user-facing API format name for the given relay mode.
// Returns an empty string when the mode is Unknown so callers can omit the metadata key.
func resolveUserAPIFormat(mode int) string {
	if mode == relaymode.Unknown {
		return ""
	}
	return relaymode.String(mode)
}

// postConsumeQuotaWithTraceID is deprecated; callers should pass IDs via QuotaConsumeDetail
func postConsumeQuotaWithTraceID(ctx context.Context, traceId string,
	usage *relaymodel.Usage,
	meta *meta.Meta,
	textRequest *relaymodel.GeneralOpenAIRequest,
	ratio float64,
	preConsumedQuota int64,
	modelRatio float64,
	channelModelRatio map[string]float64,
	groupRatio float64,
	systemPromptReset bool,
	channelModelConfigs map[string]model.ModelConfigLocal,
	channelCompletionRatio map[string]float64) (quota int64) {
	if ctx == nil {
		ctx = context.Background()
	}
	identity := billingIdentityFromContext(ctx)
	identity.traceID = traceId
	ctx = context.WithValue(ctx, billingIdentityKey{}, identity)
	return postConsumeQuota(ctx, usage, meta, textRequest, ratio, preConsumedQuota, 0, modelRatio,
		channelModelRatio, groupRatio, systemPromptReset, channelModelConfigs, channelCompletionRatio)
}

func isErrorHappened(meta *meta.Meta, resp *http.Response) bool {
	if resp == nil {
		if meta.ChannelType == channeltype.AwsClaude {
			return false
		}
		return true
	}
	if resp.StatusCode != http.StatusOK &&
		// replicate return 201 to create a task
		resp.StatusCode != http.StatusCreated {
		return true
	}
	if meta.ChannelType == channeltype.DeepL {
		// skip stream check for deepl
		return false
	}

	if meta.IsStream && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") &&
		// Even if stream mode is enabled, replicate will first return a task info in JSON format,
		// requiring the client to request the stream endpoint in the task info
		meta.ChannelType != channeltype.Replicate {
		return true
	}
	return false
}

// setSystemPrompt applies the channel system prompt and logs only its byte count.
func setSystemPrompt(ctx context.Context, request *relaymodel.GeneralOpenAIRequest, prompt string) (reset bool) {
	if prompt == "" {
		return false
	}
	if len(request.Messages) == 0 {
		return false
	}
	lg := gmw.GetLogger(ctx)
	if request.Messages[0].Role == role.System {
		request.Messages[0].Content = prompt
		lg.Info("rewrite system prompt", zap.Int("prompt_bytes", len(prompt)))
		return true
	}
	request.Messages = append([]relaymodel.Message{{
		Role:    role.System,
		Content: prompt,
	}}, request.Messages...)
	lg.Info("add system prompt", zap.Int("prompt_bytes", len(prompt)))
	return true
}
