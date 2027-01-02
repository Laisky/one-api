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
	"github.com/Laisky/one-api/common/helper"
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

	validator.LogUnknownParameters(c, requestBody)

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
	completionQuota := float64(choiceOutputLimit(textRequest)) * ratio * completionRatio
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

// estimatePreConsumedQuota is estimatePreConsumedQuotaWithCachePolicy without the
// cache decision. It returns -1 when the request cannot be priced.
func estimatePreConsumedQuota(request *relaymodel.GeneralOpenAIRequest, promptUsage *relaymodel.Usage, prices attemptPrices, meta *meta.Meta, payload any) int64 {
	quote, _, err := estimatePreConsumedQuotaWithCachePolicy(request, promptUsage, prices, meta, payload)
	if err != nil {
		return -1
	}
	return quote
}

// estimatePreConsumedQuotaWithCachePolicy quotes the reservation of a Chat request.
// Parameters: request is the validated request, promptUsage its estimated prompt,
// prices the tariff, meta the attempt and payload the request as the provider
// receives it, or request itself. Returns: the quote (-1 for an unpriceable request),
// the prompt-cache admission the dispatch must apply, and an admission refusal that
// callers surface to the client.
func estimatePreConsumedQuotaWithCachePolicy(request *relaymodel.GeneralOpenAIRequest, promptUsage *relaymodel.Usage, prices attemptPrices, meta *meta.Meta, payload any) (int64, promptCacheAdmission, error) {
	promptTokens := 0
	if promptUsage != nil {
		promptTokens = promptUsage.PromptTokens
	}
	normalInputRate := prices.inputRatio()
	promptInputRate, processingFactor := normalInputRate, 1.0
	var input quotautil.ComputeInput
	var imageHold int64
	if meta != nil {
		input = prices.computeInput(meta, request.Model, promptUsage)
		var err error
		imageHold, err = nativeNano3ImageAdmission(input, meta)
		if err != nil {
			return -1, promptCacheAdmission{}, err
		}
		provider := input.PricingAdaptor
		// A generation is priced once regardless of token estimates or receipts.
		// Admission rejects unresolved contracts before this estimate can authorize work.
		base, known := pricing.ResolveModelConfig(request.Model, nil, provider, meta.StartTime)
		if known && base.PricingProvenance != nil && base.PricingProvenance.Unit == relayadaptor.TariffUnitGeneration {
			input.Usage = &relaymodel.Usage{}
			return quotautil.Compute(input).TotalQuota, promptCacheAdmission{}, nil
		}
		if meta.Mode == relaymode.Embeddings && promptUsage != nil {
			return quotautil.EstimateEmbeddingAdmission(input, config.PreConsumedQuota), promptCacheAdmission{}, nil
		}
		processingFactor = quotautil.ProcessingAdmissionFactor(input)
		cfg, _ := pricing.ResolveModelConfigRatioOnly(request.Model, prices.configs, provider, meta.StartTime)
		promptInputRate = quotautil.FlatAdmissionPromptRate(normalInputRate, prices.groupRatio, cfg)
		contract := promptCacheContractFor(meta, request.Model)
		if contract.completeAdmission(cfg) {
			count := 1
			if request.N != nil {
				count = *request.N
			}
			cache, err := decideTierAdmissionCacheWrites(meta, request.Model, payload)
			if err != nil {
				return -1, promptCacheAdmission{}, errors.Wrap(err, "inspect tiered chat cache controls")
			}
			quote, applies, err := quotautil.EstimateTierAdmission(input, choiceOutputLimit(request), config.PreConsumedQuota, contract.quoteOptions(cache, count))
			if applies {
				if err != nil {
					return -1, promptCacheAdmission{}, nil
				}
				return helper.SaturatingAdd(quote, imageHold), cache, nil
			}
		}
	}
	promptInputRate = requestedCacheWrites(payload).union(usageCacheWrites(promptUsage)).flatPromptRate(input, promptInputRate)
	quote := getPreConsumedQuota(request, promptTokens, normalInputRate, promptInputRate, prices.completionRatio)
	if quote < 0 && promptInputRate > normalInputRate {
		return 0, promptCacheAdmission{}, errors.New("flat cache admission quote exceeds quota range")
	}
	quote = scaleProcessingQuote(quote, processingFactor)
	if quote < 0 {
		return quote, promptCacheAdmission{}, nil
	}
	return helper.SaturatingAdd(helper.SaturatingAdd(quote, imageHold), quotautil.AdmissionAudioQuota(input, chatOutputLimit(request))), promptCacheAdmission{}, nil
}

// choiceOutputLimit returns the output tokens that a Chat request permits for one
// choice, or zero when the client states no limit.
func choiceOutputLimit(request *relaymodel.GeneralOpenAIRequest) int {
	if request.MaxCompletionTokens != nil && *request.MaxCompletionTokens > 0 {
		return *request.MaxCompletionTokens
	}
	return request.MaxTokens
}

// chatOutputLimit returns the output tokens that a Chat request permits over all of
// its choices, saturating at the largest integer, or zero without a limit.
func chatOutputLimit(request *relaymodel.GeneralOpenAIRequest) int {
	choices := 1
	if request.N != nil {
		choices = *request.N
	}
	return saturatingOutputLimit(choiceOutputLimit(request), choices)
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

// preConsumeQuota reserves quota before the upstream request is sent. Parameters: c
// holds the converted request if there is one, request and promptUsage are what the
// quote prices, prices is the tariff and meta the attempt. It returns the amount
// reserved or an API error for insufficient balance or an invalid Jina budget or
// pricing contract.
func preConsumeQuota(c *gin.Context, request *relaymodel.GeneralOpenAIRequest, promptUsage *relaymodel.Usage, prices attemptPrices, meta *meta.Meta) (int64, *relaymodel.ErrorWithStatusCode) {
	recordOutputAdmission(c, nil)
	if meta.ChannelType == channeltype.Jina {
		return preConsumeJinaQuota(c, meta)
	}
	pricedUsage, payload := convertedProcessingUsage(c, promptUsage), tierAdmissionPreparedPayload(c, request)
	var requotes []func(output int) int64
	quoteAt := func(name string, inputRatio, outputRatio float64) (int64, error) {
		choice, choicePrices := *request, prices
		choice.Model = name
		choicePrices.modelRatio, choicePrices.completionRatio = inputRatio, outputRatio
		requotes = append(requotes, func(output int) int64 {
			bounded := choice
			bounded.MaxTokens, bounded.MaxCompletionTokens, bounded.N = output, nil, nil
			return estimatePreConsumedQuota(&bounded, pricedUsage, choicePrices, meta, payload)
		})
		quote, _, err := estimatePreConsumedQuotaWithCachePolicy(&choice, pricedUsage, choicePrices, meta, payload)
		return quote, err
	}
	quote, cacheErr := quoteAt(request.Model, prices.modelRatio, prices.completionRatio)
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
	tools := helper.SaturatingAdd(tooling.ConservativeDeepSeekToolQuota(c), c.GetInt64(ctxkey.ResponseFallbackToolAllowanceQuota))
	tools = helper.SaturatingAdd(tools, chatClaudeAdvisorQuota(c, request, prices.computeInput(meta, request.Model, promptUsage)))
	if quote >= 0 {
		quote = helper.SaturatingAdd(quote, tools)
	}
	if meta.Mode == relaymode.ChatCompletions || meta.Mode == relaymode.Completions {
		admission := &outputAdmission{payload: request, capped: choiceOutputLimit(request) > 0}
		if !admission.capped {
			admission.requote = dearestRequote(requotes, tools)
		}
		recordOutputAdmission(c, admission)
	}
	return reservePaidRequestQuota(c, meta, quote, "chat_preconsume")
}

// postConsumeQuota computes and records the final charge of a Chat-shaped request.
// Parameters: ctx is the detached billing context, usage the provider's receipt,
// preConsumed the reservation, incrementallyCharged what a stream or a tool loop
// charged on top of it, systemPromptReset whether the channel replaced the system
// prompt, and prices the tariff. It returns the charge.
//
// A provider that reports no usage must make the request neither free nor invisible:
// reconciling at zero would refund the estimate, and skipping the settlement would
// strand the provisional log row, which every Logs query filters out. Such a request
// settles at what was already debited, less an output limit only the reservation
// assumed.
func postConsumeQuota(ctx context.Context, usage *relaymodel.Usage, meta *meta.Meta, request *relaymodel.GeneralOpenAIRequest,
	preConsumed, incrementallyCharged int64, systemPromptReset bool, prices attemptPrices) (quota int64) {
	reservation := preConsumed + incrementallyCharged
	unmeasured := settleUnmeasuredOutput(ctx, meta, request.Model, prices.configs, usage, reservation)
	settledAtEstimate := false
	fields := []zap.Field{zap.Int64("pre_consumed_quota", preConsumed), zap.String("model", request.Model)}
	if usage == nil {
		if lg := gmw.GetLogger(ctx); meta.Mode == relaymode.Moderations {
			lg.Debug("a moderation answer states no usage; settling at the pre-consumed estimate", fields...)
		} else {
			lg.Error("post-billing received no usage; settling at the pre-consumed estimate", fields...)
		}
		usage, settledAtEstimate = &relaymodel.Usage{}, true
	} else if !hasBillableUsage(usage) && preConsumed > 0 {
		gmw.GetLogger(ctx).Warn("post-billing received zero usage; settling at the pre-consumed estimate", fields...)
		settledAtEstimate = true
	}
	if settledAtEstimate && unmeasured.hidden > 0 {
		usage, settledAtEstimate = unmeasured.usage, false
	}

	result := quotautil.Compute(prices.computeInput(meta, request.Model, usage))
	if retainUnpricedUsage(ctx, usage, result) {
		unmeasured.retain(usage, meta, result, reservation)
	}
	// An output media charge (applyOutputImageCharges) may already carry a reason.
	usage.BillingUpperBoundReason = cmp.Or(result.UpperBoundReason, usage.BillingUpperBoundReason)

	quota = exactJinaUsageQuota(ctx, meta, usage, result.TotalQuota, reservation,
		result.UsedModelRatio, result.UsedCompletionRatio, prices.groupRatio,
		resolveJinaEmbeddingBlock(meta, request.Model, prices.configs))
	if !hasBillableUsage(usage) {
		quota = 0
	}
	if usage.BillingEstimateReason != "" {
		quota = max(quota, unmeasured.floor, usage.BillingEstimateQuotaFloor)
	}
	if settledAtEstimate {
		quota = max(unmeasured.floor, usage.BillingEstimateQuotaFloor)
		if quota > 0 || meta.Mode != relaymode.Moderations {
			// A free moderation model costs nothing whatever its answer omits.
			usage.BillingEstimateReason = lostUsageReason
		}
	}

	settleTokenCharge(ctx, meta, usage, unmeasured, billing.PostConsumeQuotaDetailed, billing.QuotaConsumeDetail{
		QuotaDelta:         quota - reservation,
		TotalQuota:         quota,
		PromptTokens:       result.PromptTokens,
		CompletionTokens:   result.CompletionTokens,
		ModelRatio:         result.UsedModelRatio,
		GroupRatio:         prices.groupRatio,
		ModelName:          request.Model,
		SystemPromptReset:  systemPromptReset,
		CompletionRatio:    result.UsedCompletionRatio,
		CachedPromptTokens: result.CachedPromptTokens,
		Metadata:           UpperBoundMetadata(chargeMetadata(usage, result), usage.BillingUpperBoundReason),
	})
	return quota
}

// chargeMetadata returns the log metadata that explains a token charge: its cache
// writes, why it is an estimate and whether the provider's own cost set it.
func chargeMetadata(usage *relaymodel.Usage, result quotautil.ComputeResult) model.LogMetadata {
	metadata := model.AppendCacheWriteTokensMetadata(nil, usage.CacheWrite5mTokens, usage.CacheWrite1hTokens)
	return reportedCostFloorMetadata(billingEstimateMetadata(metadata, usage.BillingEstimateReason), usage, result)
}

// settleTokenCharge writes the ledger entry of a token-priced request. Parameters: ctx
// carries the request's identifiers, which a detached settlement must not read from a
// recycled gin context, meta is the attempt, usage its receipt, unmeasured the output
// estimate that labels the entry, write the ledger and detail the charge, whose
// remaining fields are completed here.
func settleTokenCharge(ctx context.Context, meta *meta.Meta, usage *relaymodel.Usage, unmeasured unmeasuredSettlement, write func(billing.QuotaConsumeDetail), detail billing.QuotaConsumeDetail) {
	identity := billingIdentityFromContext(ctx)
	if meta.TokenId <= 0 || meta.UserId <= 0 || meta.ChannelId <= 0 {
		gmw.GetLogger(ctx).Error("meta information incomplete, cannot post consume quota",
			zap.Int("meta_token_id", meta.TokenId),
			zap.Int("meta_user_id", meta.UserId),
			zap.Int("meta_channel_id", meta.ChannelId),
			zap.String("request_id", identity.requestID),
			zap.String("trace_id", identity.traceID),
		)
		return
	}
	detail.Ctx = ctx
	detail.TokenId, detail.TokenUUID, detail.TokenName = meta.TokenId, meta.TokenUUID, meta.TokenName
	detail.UserId, detail.UserUUID = meta.UserId, meta.UserUUID
	detail.ChannelId, detail.ChannelUUID = meta.ChannelId, meta.ChannelUUID
	detail.OriginModelName, detail.IsStream, detail.StartTime = meta.OriginModelName, meta.IsStream, meta.StartTime
	detail.ToolsCost = usage.ToolsCost
	detail.CacheWrite5mTokens, detail.CacheWrite1hTokens = usage.CacheWrite5mTokens, usage.CacheWrite1hTokens
	detail.Metadata = unmeasured.label(toolEstimateMetadata(detail.Metadata, identity.toolSummary))
	detail.RequestId, detail.TraceId, detail.ProvisionalLogId = identity.requestID, identity.traceID, identity.provisionalLogID
	detail.UserAPIFormat, detail.UpstreamAPIFormat = resolveMetaUserAPIFormat(meta), apitype.String(meta.APIType)
	detail.UpstreamEndpoint, detail.ToolUsageSummary = meta.UpstreamRequestURL, identity.toolSummary
	write(detail)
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
