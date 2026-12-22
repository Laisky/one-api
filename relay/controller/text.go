package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/render"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/common/structuredjson"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/streaming"
	"github.com/Laisky/one-api/relay/tooling"
)

// RelayTextHelper validates, dispatches, and bills a text or embeddings request.
// It returns an API error for request, upstream, or response failures; response
// errors with usage still proceed to final settlement.
func RelayTextHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)
	meta := metalib.GetByContext(c)
	if err := logClientRequestPayload(c, "chat_completions"); err != nil {
		return openai.ErrorWrapper(err, "invalid_text_request", http.StatusBadRequest)
	}

	// BUG: should not override meta.BaseURL and meta.ChannelId outside of metalib.GetByContext
	// meta.BaseURL = c.GetString(ctxkey.BaseURL)
	// meta.ChannelId = c.GetInt(ctxkey.ChannelId)

	// get & validate textRequest
	textRequest, err := getAndValidateTextRequest(c, meta.Mode)
	if err != nil {
		// ErrorWrapper will log the error, so we don't need to log it here
		return openai.ErrorWrapper(err, "invalid_text_request", http.StatusBadRequest)
	}
	meta.IsStream = textRequest.Stream
	c.Set(ctxkey.ChatStreamUsageRequested, textRequest.Stream && textRequest.StreamOptions != nil && textRequest.StreamOptions.IncludeUsage)
	c.Set(ctxkey.ChatStreamUsageHidden, false)

	// map model name
	meta.OriginModelName = textRequest.Model
	textRequest.Model = meta.ActualModelName
	meta.ActualModelName = textRequest.Model
	if tariffErr := validateNativeNanoImageTariff(c, meta); tariffErr != nil {
		return tariffErr
	}
	if tariffErr := validateOutputMediaTariff(c, meta, textRequest.Modalities); tariffErr != nil {
		return tariffErr
	}
	applyThinkingQueryToChatRequest(c, textRequest, meta)
	if choiceErr := planAttemptFields(c, meta); choiceErr != nil {
		return choiceErr
	}
	// set system prompt if not empty
	systemPromptReset := setSystemPrompt(ctx, textRequest, meta.ForcedSystemPrompt)

	// get channel-specific pricing if available
	var channelRecord *model.Channel
	var channelModelRatio map[string]float64
	var channelModelConfigs map[string]model.ModelConfigLocal
	var channelCompletionRatio map[string]float64
	if channelModel, ok := c.Get(ctxkey.ChannelModel); ok {
		if channel, ok := channelModel.(*model.Channel); ok {
			channelRecord = channel
			// Get from unified ModelConfigs only (after migration)
			channelModelRatio = channel.GetModelRatioFromConfigsWithContext(ctx)
			channelModelConfigs = channel.GetModelPriceConfigsWithContext(ctx)
			channelCompletionRatio = channel.GetCompletionRatioFromConfigsWithContext(ctx)
		}
	}

	requestAdaptor := relay.GetAdaptor(meta.APIType)
	if requestAdaptor == nil {
		return openai.ErrorWrapper(errors.Errorf("invalid api type: %d", meta.APIType), "invalid_api_type", http.StatusBadRequest)
	}

	if responseFallbackLowersToClaude(meta) {
		openai.ApplyAllowedTools(textRequest)
	}
	registry, mcpToolNames, regErr := expandMCPBuiltinsInChatRequest(c, meta, channelRecord, requestAdaptor, textRequest)
	if regErr != nil {
		return openai.ErrorWrapper(regErr, "mcp_tool_registry_failed", http.StatusBadRequest)
	}
	if chosen, ok := chosenDeclaredTool(textRequest.ToolChoice, textRequest.Tools, registry); ok {
		textRequest.ToolChoice = chosen
	}
	clientStream := textRequest.Stream
	if registry != nil {
		textRequest.ToolChoice = normalizeChatToolChoiceForMCP(textRequest.ToolChoice, mcpToolNames)
		if textRequest.Stream {
			lg.Debug("gateway tools run in buffered provider rounds")
			textRequest.Stream, textRequest.StreamOptions = false, nil
			meta.IsStream = false
		}
	}

	requestAdaptor = adaptorForServerTools(meta, requestAdaptor, chatDeclaresServerTool(textRequest))

	// get model ratio using three-layer pricing system
	pricingAdaptor := resolvePricingAdaptor(meta)
	modelRatio := pricing.ResolveModelRatioAt(textRequest.Model, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	completionRatio := pricing.ResolveCompletionRatioAt(textRequest.Model, channelModelConfigs, channelCompletionRatio, pricingAdaptor, meta.StartTime)
	// groupRatio := billingratio.GetGroupRatio(meta.Group)
	groupRatio := c.GetFloat64(ctxkey.ChannelRatio)

	ratio := modelRatio * groupRatio
	if err := applyGoogleChatAdmission(meta, textRequest, false); err != nil {
		return wrapConvertRequestError(err)
	}
	if err := tooling.ValidateChatBuiltinTools(c, textRequest, meta, channelRecord, requestAdaptor); err != nil {
		return openai.ErrorWrapper(err, builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	if searchErr := planChatClaudeWebSearch(c, meta, channelRecord, requestAdaptor, textRequest, mcpToolNames); searchErr != nil {
		return searchErr
	}
	if limitErr := shareClaudeToolCalls(c, meta, textRequest, textRequest.MaxToolCalls, registry); limitErr != nil {
		return limitErr
	}
	if toolErr := planChatClaudeTools(c, meta, channelRecord, requestAdaptor, textRequest, registry != nil); toolErr != nil {
		return toolErr
	}

	// Normalize provider-visible instructions, defaults and output limits
	// before counting or reserving. Conversion mutates the canonical chat view;
	// retain the serialized result for the single ordinary upstream dispatch.
	if requiresJSONSchemaDowngrade(meta, textRequest) {
		structuredjson.EnsureInstruction(textRequest)
		textRequest.ResponseFormat = nil
	}
	stampDefaultMaxTokens(meta, textRequest, channelModelConfigs, pricingAdaptor)
	requestAdaptor.Init(meta)
	requestBody, err := getRequestBody(c, meta, textRequest, requestAdaptor, systemPromptReset)
	if err != nil {
		return wrapConvertRequestError(err)
	}

	// pre-consume quota
	promptUsage, bizErr := estimatePromptUsage(c, meta, textRequest)
	if bizErr != nil {
		// The returned error is logged once by the relay outcome at its
		// status-derived level; this DEBUG line only adds admission context.
		lg.Debug("estimatePromptUsage failed",
			zap.Int("status_code", bizErr.StatusCode),
			zap.String("err_msg", bizErr.Message))
		return bizErr
	}
	promptTokens := promptUsage.PromptTokens
	meta.PromptTokens = promptTokens
	preConsumedQuota, bizErr := preConsumeQuota(c, preparedChatQuotaRequest(c, textRequest), promptUsage, modelRatio, completionRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta)
	if bizErr != nil {
		// The returned error is logged once by the relay outcome at its
		// status-derived level; this DEBUG line only adds admission context.
		lg.Debug("preConsumeQuota failed",
			zap.Int("status_code", bizErr.StatusCode),
			zap.String("err_msg", bizErr.Message))
		return bizErr
	}
	markPreConsumed(c, preConsumedQuota)
	defer billingAuditSafetyNet(c)

	logged := *meta
	logged.IsStream = clientStream // the rounds of a tool loop are buffered, its answer is not
	provisionalLogId := recordProvisionalLog(c, &logged, textRequest.Model, preConsumedQuota)
	c.Set(ctxkey.ProvisionalLogId, provisionalLogId)

	var tracker *streaming.QuotaTracker
	// Jina enforces its own full-reservation provider contract. Other streams
	// share observation, atomic incremental funding and final reconciliation.
	if textRequest.Stream && meta.ChannelType != channeltype.Jina {
		tracker = streaming.NewQuotaTracker(streaming.QuotaTrackerParams{TokenCounter: openai.CountTokenText,
			UserID:                 meta.UserId,
			TokenID:                meta.TokenId,
			ChannelID:              meta.ChannelId,
			ModelName:              textRequest.Model,
			PromptTokens:           promptTokens,
			ModelRatio:             modelRatio,
			ChannelModelRatio:      channelModelRatio,
			GroupRatio:             groupRatio,
			PreConsumedQuota:       preConsumedQuota,
			QuotedQuota:            estimatePreConsumedQuota(preparedChatQuotaRequest(c, textRequest), convertedProcessingUsage(c, promptUsage), modelRatio, completionRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta, tierAdmissionPreparedPayload(c, textRequest)),
			ChannelModelConfigs:    channelModelConfigs,
			ChannelCompletionRatio: channelCompletionRatio,
			PricingAdaptor:         pricingAdaptor,
			RequestTime:            meta.StartTime,
			ServiceTier:            meta.ServiceTier,
			ResidencyMultiplier:    adaptor.ResidencyMultiplier(pricingAdaptor, meta),
			RequestAudio:           meta.RequestAudio,
			FlushInterval:          time.Duration(config.StreamingBillingIntervalSec) * time.Second,
			Ctx:                    gmw.Ctx(c),
		})
		streaming.StoreTracker(c, tracker)
		defer bindStreamingUpstreamContext(c)()

	}

	if registry != nil {
		response, usage, mcpSummary, incrementalCharged, execErr := executeChatMCPToolLoop(c, meta, textRequest, registry, preConsumedQuota)
		meta.IsStream = clientStream
		metalib.Set2Context(c, meta)
		if execErr != nil && usage == nil {
			releaseUnpaidLoopHold(ctx, c, execErr, preConsumedQuota, incrementalCharged, meta.TokenId, "mcp_tool_loop_failed")
			return execErr
		}
		applyOutputImageCharges(c, &usage, meta)
		applyOutputVideoCharges(c, &usage, meta)
		tooling.ApplyBuiltinToolCharges(c, &usage, meta, channelRecord, requestAdaptor)
		recordMCPSummary(c, mcpSummary)

		if execErr == nil {
			wireResponse := response
			if chatProviderMetadataScope(meta) == relaymodel.ProviderMetadataNative {
				wireResponse = gemini.ChatResponseForWire(c, response)
			}
			var err error
			if clientStream {
				err = streamChatLoopAnswer(c, wireResponse)
			} else {
				c.Status(http.StatusOK)
				err = render.JSON{Data: wireResponse}.Render(c.Writer)
			}
			if err != nil {
				execErr = openai.ErrorWrapper(err, "write_mcp_response_failed", http.StatusInternalServerError)
			}
		}
		markResponseSettlement(c, usage, execErr)

		// Preserve the reservation for the single final delta settlement below.
		if usage != nil {
			userId := strconv.Itoa(meta.UserId)
			username := c.GetString(ctxkey.Username)
			if username == "" {
				username = "unknown"
			}
			group := meta.Group
			if group == "" {
				group = "default"
			}

			apiFormat := c.GetString(ctxkey.APIFormat)
			if apiFormat == "" {
				apiFormat = "unknown"
			}
			apiType := relaymode.String(meta.Mode)
			tokenId := strconv.Itoa(meta.TokenId)

			metrics.Recorder().RecordRelayRequest(
				meta.StartTime,
				meta.ChannelId,
				channeltype.IdToName(meta.ChannelType),
				meta.ActualModelName,
				userId,
				group,
				tokenId,
				apiFormat,
				apiType,
				execErr == nil,
				usage.PromptTokens,
				usage.CompletionTokens,
				0,
			)

			userBalance := float64(getUserQuotaFromContext(c))
			metrics.Recorder().RecordUserMetrics(
				userId,
				username,
				group,
				0,
				usage.PromptTokens,
				usage.CompletionTokens,
				userBalance,
			)

			metrics.Recorder().RecordModelUsage(meta.ActualModelName, channeltype.IdToName(meta.ChannelType), time.Since(meta.StartTime))
		}

		quotaId := c.GetInt(ctxkey.Id)
		requestId := c.GetString(ctxkey.RequestId)
		markBillingReconciled(c)
		runPostBillingWithTimeout(detachForBilling(c), "postBilling", lg, postBillingTimeoutInfo{
			userID:              meta.UserId,
			channelID:           meta.ChannelId,
			model:               textRequest.Model,
			requestID:           requestId,
			startTime:           meta.StartTime,
			estimatedQuota:      func() float64 { return float64(usage.PromptTokens+usage.CompletionTokens) * ratio },
			guardTimeoutLog:     func() bool { return usage != nil },
			logMessage:          "CRITICAL BILLING TIMEOUT",
			includeElapsedField: true,
		}, func(ctx context.Context) {
			quota := postConsumeQuota(ctx, usage, meta, textRequest, ratio, preConsumedQuota, incrementalCharged, modelRatio, channelModelRatio, groupRatio, systemPromptReset, channelModelConfigs, channelCompletionRatio)
			if requestId != "" {
				if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, quota); err != nil {
					lg.Error("update user request cost failed", zap.Error(err), zap.String("request_id", requestId))
				}
			}
		})
		return execErr
	}

	// Dispatch the admitted provider payload. The checkpoint optimization may
	// replace just the input with a delta tied to the prior upstream response.
	// When that cannot preserve the admitted cache policy, replay the full body.
	if newBody, matched := matchChatCheckpoint(c, meta, textRequest); matched {
		requestBody = bytes.NewReader(newBody)
	}

	// do request
	resp, err := requestAdaptor.DoRequest(c, meta, requestBody)
	if err != nil {
		// A transport error after dispatch does not prove Cohere rejected work.
		// Settle the existing allowance once before the outer retry decision.
		if c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) &&
			retainDeepSeekToolAttempt(c, preConsumedQuota, meta.TokenId, "transport_uncertain") {
			// The admitted hosted tool may have run before transport failure.
		} else if shouldSkipPreConsumedRefund(c) {
			settleRetainedRequestAdmission(c, preConsumedQuota, meta.TokenId, "do_request_failed")
		} else {
			// Own both the refund and ledger reconciliation before the deferred audit.
			// The detached lifecycle survives cancellation without duplicate credits.
			scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, doRequestRefundReason(err))
		}
		// ErrorWrapper will log the error, so we don't need to log it here
		return wrapDoRequestError(err)
	}
	upstreamCapture, receipt := wrapUpstreamResponse(resp), observeAnswerReceipt(resp)
	tooling.ObserveHostedTools(c, meta, resp)
	answer := observeAnswer(meta, resp)
	// Immediately record a provisional request cost using the estimated base quota
	// even if we decided not to pre-consume physically (trusted user/token path).
	// This ensures user-cancelled requests are still tracked and later reconciled.
	{
		quotaId := c.GetInt(ctxkey.Id)
		requestId := c.GetString(ctxkey.RequestId)
		estimated := estimatePreConsumedQuota(textRequest, promptUsage, modelRatio, completionRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta)
		if requestId == "" {
			lg.Warn("request id missing when recording provisional user request cost")
		} else if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, estimated); err != nil {
			lg.Warn("record provisional user request cost failed", zap.Error(err), zap.String("request_id", requestId))
		}
	}
	// A provider error carrying a usage receipt is paid work: settle it below
	// like any errored response with usage instead of refunding or replaying it.
	var paidErrorUsage *relaymodel.Usage
	if isErrorHappened(meta, resp) {
		if paidErrorUsage = paidUpstreamErrorUsage(c, meta, requestAdaptor, resp); paidErrorUsage == nil {
			paidErrorUsage = receipt.peek(c, resp)
		}
	}
	if paidErrorUsage == nil && isErrorHappened(meta, resp) {
		if retainDeepSeekToolAttempt(c, preConsumedQuota, meta.TokenId, "upstream_http_error") {
			return RelayErrorHandlerWithContext(c, resp)
		}
		// refund pre-consumed quota under lifecycle management so shutdown waits for it
		recordUpstreamErrorAnswer(c, resp)
		scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "upstream_http_error")
		// Reconcile provisional record to 0 since upstream returned error
		quotaId := c.GetInt(ctxkey.Id)
		requestId := c.GetString(ctxkey.RequestId)
		if err := recordZeroCostAfterFailure(c, quotaId, requestId); err != nil {
			lg.Warn("update user request cost to zero failed", zap.Error(err))
		}
		return RelayErrorHandlerWithContext(c, resp)
	}

	// do response
	c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
	var usage *relaymodel.Usage
	var respErr *relaymodel.ErrorWithStatusCode
	unanswered := false
	if paidErrorUsage != nil {
		usage, respErr = paidErrorUsage, RelayErrorHandlerWithContext(c, resp)
	} else if respErr = awaitStreamOpening(c, meta, resp); respErr != nil {
		unanswered = true // the client got nothing, so the retry policy owns the reservation
	} else {
		usage, respErr = requestAdaptor.DoResponse(c, resp, meta)
		usage = openai_compatible.CompleteDeliveredUsage(c, usage)
		usage = receipt.recover(c, usage, respErr)
	}
	answer.attach(c, meta, usage)
	applyNativeGoogleUsageEvidence(c, usage)
	applyEmbeddingInputEvidence(c, meta, usage)
	if upstreamCapture != nil {
		logUpstreamResponseFromCapture(lg, resp, upstreamCapture, "chat_completions")
	} else {
		logUpstreamResponseFromBytes(lg, resp, nil, "chat_completions")
	}
	if respErr != nil {
		if usage == nil && tooling.ConservativeDeepSeekToolQuota(c) > 0 {
			usage = &relaymodel.Usage{BillingEstimateReason: "deepseek_tool_response_missing_usage"}
		}
		// If usage is available even though writing to client failed (e.g., client cancelled),
		// proceed to billing to ensure forwarded requests are charged; do not refund pre-consumed quota.
		// Otherwise, refund pre-consumed quota and return error.
		if usage == nil && (unanswered || tracker == nil || !shouldSkipPreConsumedRefund(c)) {
			if refundClaudeAdmission(c, respErr, preConsumedQuota, meta.TokenId) {
				return respErr
			}
			_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "do_response_failed_without_usage")
			return respErr
		}
		// Fall through to billing with available usage
	}

	if respErr == nil {
		// ST-022: record a stateless-client continuation checkpoint when this Chat
		// request was served by a Responses upstream. No-op otherwise; never fatal.
		recordChatCheckpoint(c, meta, textRequest)
	}

	// Enforcement failure stops future work but cannot discard a verified
	// receipt or the final delta for work already bought from the provider.
	// Apply measured image charges before the tracker enforces the final receipt,
	// so separately priced image tokens are not also funded as text tokens.
	imageChargedBeforeFinalization := usage != nil
	if imageChargedBeforeFinalization {
		applyOutputImageCharges(c, &usage, meta)
	}
	usage, incrementalCharged, respErr := finalizeStreamingUsage(tracker, usage, respErr)
	answer.attach(c, meta, usage) // the tracker estimates the usage of a broken stream

	if !imageChargedBeforeFinalization {
		applyOutputImageCharges(c, &usage, meta)
	}
	applyOutputVideoCharges(c, &usage, meta)
	dropTokenBilledAdvisorCalls(c, channelRecord)
	tooling.ApplyBuiltinToolCharges(c, &usage, meta, channelRecord, requestAdaptor)

	// post-consume quota
	quotaId := c.GetInt(ctxkey.Id)
	// Preserve the reservation for the single final delta settlement below.
	if usage != nil {
		// Get user information for metrics
		userId := strconv.Itoa(meta.UserId)
		username := c.GetString(ctxkey.Username)
		if username == "" {
			username = "unknown"
		}
		group := meta.Group
		if group == "" {
			group = "default"
		}

		// Record relay request metrics with actual usage
		apiFormat := c.GetString(ctxkey.APIFormat)
		if apiFormat == "" {
			apiFormat = "unknown"
		}
		apiType := relaymode.String(meta.Mode)
		tokenId := strconv.Itoa(meta.TokenId)

		metrics.Recorder().RecordRelayRequest(
			meta.StartTime,
			meta.ChannelId,
			channeltype.IdToName(meta.ChannelType),
			meta.ActualModelName,
			userId,
			group,
			tokenId,
			apiFormat,
			apiType,
			true,
			usage.PromptTokens,
			usage.CompletionTokens,
			0, // Will be calculated in postConsumeQuota
		)

		// Record user metrics
		userBalance := float64(getUserQuotaFromContext(c))
		metrics.Recorder().RecordUserMetrics(
			userId,
			username,
			group,
			0,
			usage.PromptTokens,
			usage.CompletionTokens,
			userBalance,
		)

		// Record model usage metrics
		metrics.Recorder().RecordModelUsage(meta.ActualModelName, channeltype.IdToName(meta.ChannelType), time.Since(meta.StartTime))
	}

	// Capture requestId on the request goroutine BEFORE the spawn: reading it off c
	// inside the goroutine would race gin's sync.Pool recycle of the context.
	requestId := c.GetString(ctxkey.RequestId)
	markBillingReconciled(c)
	runPostBillingWithTimeout(detachForBilling(c), "postBilling", lg, postBillingTimeoutInfo{
		userID:              meta.UserId,
		channelID:           meta.ChannelId,
		model:               textRequest.Model,
		requestID:           requestId,
		startTime:           meta.StartTime,
		estimatedQuota:      func() float64 { return float64(usage.PromptTokens+usage.CompletionTokens) * ratio },
		guardTimeoutLog:     func() bool { return true },
		logMessage:          "CRITICAL BILLING TIMEOUT",
		includeElapsedField: true,
	}, func(ctx context.Context) {
		quota := postConsumeQuota(ctx, usage, meta, textRequest, ratio, preConsumedQuota, incrementalCharged, modelRatio, channelModelRatio, groupRatio, systemPromptReset, channelModelConfigs, channelCompletionRatio)
		// Reconcile request cost with final quota (override provisional pre-consumed value)
		if requestId == "" {
			lg.Warn("request id missing when finalizing user request cost")
		} else if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, quota); err != nil {
			lg.Error("update user request cost failed", zap.Error(err), zap.String("request_id", requestId))
		}
	})

	markResponseSettlement(c, usage, respErr)
	return respErr
}

// getRequestBody constructs the mapped provider payload while preserving explicit raw passthrough.
// Shared Chat DTOs exclude Claude-only controls without mutating caller-owned request fields.
func getRequestBody(c *gin.Context, meta *metalib.Meta, textRequest *relaymodel.GeneralOpenAIRequest, adaptor adaptor.Adaptor, systemPromptReset bool) (io.Reader, error) {
	lg := gmw.GetLogger(c)
	c.Set(tierAdmissionProviderBodyKey, []byte(nil))
	originalBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "get raw request body")
	}
	// Gateway-emitted provider metadata replayed by clients is scoped to the destination on
	// every branch below, so a model switch never forwards it to a provider that rejects it.
	metadataScope := chatProviderMetadataScope(meta)
	scopeChatRequestForDestination(c, meta, textRequest)
	// Decide the tier here because raw passthrough below never converts the request.
	if err := admitChatServiceTier(c, meta, textRequest); err != nil {
		return nil, errors.Wrap(err, "admit chat service tier")
	}

	if textRequest.ResponseFormat == nil &&
		!config.EnforceIncludeUsage &&
		(meta.APIType == apitype.OpenAI || (meta.APIType == apitype.Azure && !meta.AzureTargetsAnthropic())) &&
		meta.OriginModelName == meta.ActualModelName &&
		meta.ChannelType != channeltype.OpenAI &&
		meta.ChannelType != channeltype.Baichuan &&
		meta.ForcedSystemPrompt == "" &&
		// A Responses-wire upstream (Azure GPT-5, Responses-format compatible
		// channels) needs the converted body, never the raw Chat payload.
		!openai.ShouldForceResponseAPI(meta) &&
		// Provider-native embedding bodies (Doubao multimodal) are built by
		// ConvertRequest; the OpenAI bytes would reach the wrong schema.
		!openai.RequiresNativeEmbeddingBody(meta) &&
		!requiresGeminiCompatibleChatConversion(meta, textRequest) {
		c.Set(ctxkey.ConvertedRequest, textRequest)
		// Decide on decoded root keys, never on byte substrings: a JSON escape
		// or case-folded spelling of extra_body (or of any typed field) must
		// not bypass the allowlisted normalization below.
		passthroughBody, scopedCarriers, scopeErr := relaymodel.ScopeChatBodyProviderMetadata(originalBody, metadataScope)
		if scopeErr != nil {
			// The typed request is already scoped; normalize from it instead of unvetted bytes.
			lg.Debug("raw chat passthrough skipped: provider metadata scope failed", zap.Error(scopeErr))
			passthroughBody = nil
		} else if scopedCarriers > 0 {
			lg.Debug("scoped gateway provider metadata in raw chat passthrough",
				zap.String("scope", metadataScope.String()),
				zap.Int("scoped_carriers", scopedCarriers),
			)
		}
		if passthroughBody != nil {
			passthroughBody = scopePassthroughReasoning(c, meta, passthroughBody)
		}
		if passthroughBody != nil && (c.Request == nil || c.Request.URL == nil || !c.Request.URL.Query().Has("thinking")) && chatRawPassthroughSafe(passthroughBody) {
			return finalizeChatProviderBody(c, meta, passthroughBody)
		}
		jsonData, err := json.Marshal(scopeReplayedReasoning(c, meta, textRequest))
		if err != nil {
			return nil, errors.Wrap(err, "marshal chat request for passthrough normalization")
		}
		merged, stats, changed, mergeErr := mergeControlledPassthroughJSON(originalBody, jsonData, true)
		if mergeErr != nil {
			return nil, errors.Wrap(mergeErr, "normalize passthrough request fields")
		}
		if config.DebugEnabled && changed && hasPassthroughDiagnostics(stats) {
			lg.Debug("normalized chat passthrough request payload",
				zap.Int("unknown_preserved", stats.UnknownPreserved),
				zap.Int("allowed_root_preserved", stats.AllowedRootPreserved),
				zap.Int("extra_body_merged", stats.ExtraBodyMerged),
				zap.Int("extra_body_skipped", stats.ExtraBodySkipped),
				zap.Int("extra_body_rejected", stats.ExtraBodyRejected),
			)
		}
		return finalizeChatProviderBody(c, meta, merged)
	}

	typedTools := tooling.CollectChatTypedTools(textRequest)
	convertedRequest, err := adaptor.ConvertRequest(c, meta.Mode, textRequest)
	if err != nil {
		return nil, errors.Wrap(err, "convert request failed")
	}
	convertedRequest = scopeReplayedReasoning(c, meta, sanitizeConvertedChatFields(convertedRequest))
	c.Set(ctxkey.ConvertedRequest, convertedRequest)

	jsonData, err := json.Marshal(convertedRequest)
	if err != nil {
		return nil, errors.Wrap(err, "marshal converted request failed")
	}
	if err := typedTools.Require(jsonData); err != nil {
		return nil, errors.Wrap(err, "keep tools in converted request")
	}

	// When upstream expects the native OpenAI chat payload and we didn't rewrite the
	// system prompt, merge unknown user fields (e.g. encrypted extensions) back into
	// the converted JSON so we can preserve pass-through semantics. Vertex managed
	// open models use this chat envelope too; native Gemini/Claude payloads do not.
	if _, isChatPayload := convertedRequest.(*relaymodel.GeneralOpenAIRequest); isChatPayload && (meta.APIType == apitype.OpenAI || meta.APIType == apitype.Azure || meta.APIType == apitype.VertexAI) {
		allowUnknown := rebuiltChatKeepsUnknownFields(meta, textRequest, systemPromptReset)
		var omit []string
		if allowUnknown {
			if jsonData, omit, err = keepCallerChatFields(meta, originalBody, jsonData); err != nil {
				return nil, errors.Wrap(err, "keep the caller's request fields")
			}
		}
		if meta.ChannelType == channeltype.GeminiOpenAICompatible && geminiUsesNestedReasoningEffort(meta, meta.ActualModelName) {
			omit = append(omit, "temperature", "top_p", "top_k")
		}
		if merged, stats, changed, mergeErr := mergeControlledPassthroughJSON(originalBody, jsonData, allowUnknown, omit...); mergeErr == nil {
			jsonData = merged
			if config.DebugEnabled && changed && hasPassthroughDiagnostics(stats) {
				lg.Debug("merged chat request passthrough fields",
					zap.Bool("allow_unknown", allowUnknown),
					zap.Int("unknown_preserved", stats.UnknownPreserved),
					zap.Int("allowed_root_preserved", stats.AllowedRootPreserved),
					zap.Int("extra_body_merged", stats.ExtraBodyMerged),
					zap.Int("extra_body_skipped", stats.ExtraBodySkipped),
					zap.Int("extra_body_rejected", stats.ExtraBodyRejected),
				)
			}
		} else {
			return nil, errors.Wrap(mergeErr, "merge original request fields")
		}
	}

	lg.Debug("converted request", zap.ByteString("json", jsonData))
	return finalizeChatProviderBody(c, meta, jsonData)
}

// finalizeChatProviderBody applies destination-level wire policies to the final
// Chat provider bytes and records them as the exact payload admission prices.
// Parameters: c carries the request, meta identifies the destination and body
// is the serialized payload. It returns the reader to dispatch, or a client
// refusal (see applyClientPromptCacheOptions) raised before any reservation.
func finalizeChatProviderBody(c *gin.Context, meta *metalib.Meta, body []byte) (io.Reader, error) {
	body, err := applyClientPromptCacheOptions(c, meta, body)
	if err != nil {
		return nil, errors.Wrap(err, "apply prompt-cache controls")
	}
	if body, err = applyAttemptFields(meta, body); err != nil {
		return nil, errors.Wrap(err, "apply the choice of models")
	}
	recordStatedServiceTier(meta, body)
	c.Set(tierAdmissionProviderBodyKey, body)
	return bytes.NewBuffer(body), nil
}

// requiresJSONSchemaDowngrade reports whether the selected channel requires the legacy JSON-schema downgrade.
func requiresJSONSchemaDowngrade(meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest) bool {
	if meta == nil || request == nil {
		return false
	}
	if request.ResponseFormat == nil || request.ResponseFormat.JsonSchema == nil {
		return false
	}
	return deepseekcompat.UsesDeepSeekAPIContract(meta)
}
