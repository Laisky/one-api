package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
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

// relayResponseAPIThroughChat routes Response API requests through the Chat Completion fallback
func relayResponseAPIThroughChat(c *gin.Context, meta *metalib.Meta, responseAPIRequest *openai.ResponseAPIRequest) *relaymodel.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)

	// Bound input before the pending snapshot and again after hydration, even
	// when persistence is disabled, before any fallback normalization/conversion.
	hydrated, toolCatalog, stateErr := prepareResponseFallbackInput(ctx, c, meta, responseAPIRequest)
	if stateErr != nil {
		return stateErr
	}
	responseAPIRequest = hydrated
	// Only the fallback copy is canonicalized. Preserve native Responses
	// spellings and the persisted request across retries on other channels.
	if heliumHostedSearchUnsupported(meta) {
		for i, tool := range responseAPIRequest.Tools {
			switch strings.ToLower(strings.TrimSpace(tool.Type)) {
			case "web_search_2025_08_26", "web_search_preview_2025_03_11":
				responseAPIRequest.Tools[i].Type = tooling.BuiltinWebSearch
			}
		}
	}
	// Conversion and both renderers share the catalog admission validated.
	c.Set(ctxkey.ResponseFallbackToolCatalog, toolCatalog)

	inputStats, inputChanged := openai.NormalizeResponseAPIInputContentTypes(&responseAPIRequest.Input)
	dataURLStats, dataURLChanged := openai.NormalizeResponseAPIInputEmbeddedImageDataURLs(&responseAPIRequest.Input)
	if config.DebugEnabled && (inputChanged || dataURLChanged) {
		lg.Debug("normalized Response API input for chat fallback",
			zap.Int("assistant_input_text_fixed", inputStats.AssistantInputTextFixed),
			zap.Int("non_assistant_output_text_fixed", inputStats.NonAssistantOutputTextFixed),
			zap.Int("embedded_image_dataurl_redacted", dataURLStats.DataURLRedacted),
			zap.Int("embedded_image_dataurl_redacted_bytes", dataURLStats.DataURLRedactedBytes),
		)
	}

	// The conversion rewrites a choice of a hosted tool into one of a function.
	// The response states the caller's choice, so the conversion gets a copy.
	callerChoice := responseAPIRequest.ToolChoice
	forcesSearch := forcesHostedWebSearch(callerChoice)
	var err error
	if responseAPIRequest.ToolChoice, err = copyToolChoice(callerChoice); err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "copy tool_choice"), "convert_response_api_request_failed", http.StatusBadRequest)
	}
	chatRequest, err := openai.ConvertResponseAPIToChatCompletionRequestWithOptions(responseAPIRequest, toolCatalog, responseFallbackConversionOptions(meta))
	responseAPIRequest.ToolChoice = callerChoice
	if err != nil {
		if errors.Is(err, openai.ErrResponseBackgroundUnsupported) {
			return openai.ErrorWrapper(err, "background_not_supported", http.StatusBadRequest)
		}
		return openai.ErrorWrapper(err, "convert_response_api_request_failed", http.StatusBadRequest)
	}
	if forcesSearch {
		chatRequest.ToolChoice = map[string]any{"type": tooling.BuiltinWebSearch}
	}
	downstreamStream := chatRequest.Stream
	originalChatTools := append([]relaymodel.Tool(nil), chatRequest.Tools...)
	responseTools := slices.DeleteFunc(responseToolsForMCP(meta, responseAPIRequest), func(tool relaymodel.Tool) bool {
		return openai.LowersToTypedTool(tool.Type) // the converted request has it already
	})
	// The conversion applied allowed_tools to the tools that it converts.
	if mode, allowed, ok := openai.SelectAllowedTools(callerChoice, responseTools); ok {
		if responseTools = allowed; len(allowed) > 0 {
			chatRequest.ToolChoice = mode
		}
	}
	if len(responseTools) > 0 {
		chatRequest.Tools = append(chatRequest.Tools, responseTools...)
	}

	meta.Mode = relaymode.ChatCompletions
	meta.IsStream = chatRequest.Stream
	sanitizeChatCompletionRequest(chatRequest)
	meta.OriginModelName = chatRequest.Model
	chatRequest.Model = metalib.GetMappedModelName(meta.OriginModelName, meta.ModelMapping)
	meta.ActualModelName = chatRequest.Model
	// Route through the DeepSeek adaptor ONLY when the channel's upstream is
	// actually DeepSeek's API. This override changes both the request adaptor
	// and the pricing adaptor, so scoping it to real DeepSeek upstreams keeps
	// third-party hosts of DeepSeek open weights (NVIDIA, Novita, SiliconFlow,
	// ...) on their own adaptor and pricing. See
	// shouldRouteResponseFallbackThroughDeepSeek for the rationale.
	if shouldRouteResponseFallbackThroughDeepSeek(meta) {
		meta.APIType = apitype.DeepSeek
	}
	// Gateway Claude thinking blocks reach only the Claude converter; strip them
	// once the upstream is final so no other Chat upstream receives them.
	applyClaudeThinkingReplayPolicy(c, meta, responseAPIRequest.Input, chatRequest)
	applyThinkingQueryToChatRequest(c, chatRequest, meta)
	meta.RequestURLPath = "/v1/chat/completions"
	meta.ResponseAPIFallback = true
	meta.NativeResponsesUpstream = supportsNativeResponseAPI(meta)
	if c.Request != nil && c.Request.URL != nil {
		c.Request.URL.Path = "/v1/chat/completions"
		c.Request.URL.RawPath = "/v1/chat/completions"
	}
	metalib.Set2Context(c, meta)
	if tariffErr := validateNativeNanoImageTariff(c, meta); tariffErr != nil {
		return tariffErr
	}
	if choiceErr := planAttemptFields(c, meta); choiceErr != nil {
		return choiceErr
	}

	var channelRecord *model.Channel
	if channelModel, ok := c.Get(ctxkey.ChannelModel); ok {
		if channel, ok := channelModel.(*model.Channel); ok {
			channelRecord = channel
		}
	}

	requestAdaptor := relay.GetAdaptor(meta.APIType)
	if requestAdaptor == nil {
		return openai.ErrorWrapper(errors.New("invalid api type"), "invalid_api_type", http.StatusBadRequest)
	}

	registry, mcpToolNames, regErr := expandMCPBuiltinsInChatRequest(c, meta, channelRecord, requestAdaptor, chatRequest)
	if regErr != nil {
		return openai.ErrorWrapper(regErr, "mcp_tool_registry_failed", http.StatusBadRequest)
	}
	if registry == nil && len(responseTools) > 0 {
		chatRequest.Tools = originalChatTools
	}
	if registry != nil {
		registry.limits.limitTotal(responseAPIRequest.MaxToolCalls)
		if prunedTools := pruneResponseOnlyToolsAfterMCPExpansion(chatRequest); len(prunedTools) > 0 {
			lg.Debug("pruned response-only tools after mcp expansion", zap.Strings("tools", prunedTools))
		}
		chatRequest.ToolChoice = normalizeChatToolChoiceForMCP(chatRequest.ToolChoice, mcpToolNames)
		if chatRequest.Stream {
			lg.Debug("mcp tool execution uses non-streaming upstream rounds")
			chatRequest.Stream, chatRequest.StreamOptions = false, nil
			meta.IsStream = false
		}
	}

	if chosen, ok := chosenDeclaredTool(callerChoice, chatRequest.Tools, registry); ok {
		chatRequest.ToolChoice = chosen
	}

	origWriter := c.Writer
	var capture *responseCaptureWriter
	if !meta.IsStream {
		capture = newResponseCaptureWriter(origWriter)
		c.Writer = capture
		defer func() {
			c.Writer = origWriter
		}()
	}

	c.Set(ctxkey.ResponseAPIRequestOriginal, responseAPIRequest)
	if chatRequest.Stream {
		c.Set(ctxkey.ResponseStreamRewriteHandler, newChatToResponseStreamBridge(c, meta, responseAPIRequest))
	} else {
		c.Set(ctxkey.ResponseRewriteHandler, func(gc *gin.Context, status int, textResp *openai_compatible.SlimTextResponse) error {
			if capture != nil {
				prevWriter := gc.Writer
				gc.Writer = origWriter
				defer func() {
					gc.Writer = prevWriter
				}()
			}
			return renderChatResponseAsResponseAPI(gc, status, textResp, responseAPIRequest, meta)
		})
	}

	// Include original Responses tool declarations that Chat conversion omits.
	responseToolRequests := tooling.CollectResponseBuiltins(responseAPIRequest)
	for name := range mcpToolNames {
		delete(responseToolRequests, name)
	}
	_, responseRequestedSearch := responseToolRequests["web_search"]
	if err := applyGoogleChatAdmission(meta, chatRequest, responseRequestedSearch); err != nil {
		return wrapConvertRequestError(err)
	}
	addResponseGoogleTools(c, meta, responseAPIRequest, chatRequest, mcpToolNames, responseToolRequests)
	if err := tooling.ValidateResponseBuiltinToolsWithExclusions(responseAPIRequest, meta, channelRecord, requestAdaptor, mcpToolNames); err != nil {
		return openai.ErrorWrapper(err, builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	if len(responseToolRequests) > 0 {
		quotes, quoteErr := tooling.BuiltinToolQuotes(gmw.Ctx(c), responseAPIRequest.Model, meta, channelRecord, requestAdaptor, responseToolRequests)
		if quoteErr != nil {
			return openai.ErrorWrapper(quoteErr, builtinToolAdmissionErrorCode(quoteErr), http.StatusBadRequest)
		}
		tooling.RecordConservativeDeepSeekTools(c, meta, quotes, nil)
	}
	if err := tooling.ValidateChatBuiltinTools(c, chatRequest, meta, channelRecord, requestAdaptor); err != nil {
		return openai.ErrorWrapper(err, builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	// Forward the admitted hosted web search as a Claude server tool where the
	// platform runs and meters it; its allowance joins the reservation below.
	if searchErr := planResponseFallbackClaudeWebSearch(c, meta, channelRecord, requestAdaptor, responseAPIRequest, chatRequest, registry != nil, mcpToolNames); searchErr != nil {
		return searchErr
	}
	if limitErr := shareClaudeToolCalls(c, meta, chatRequest, responseAPIRequest.MaxToolCalls, registry); limitErr != nil {
		return limitErr
	}
	if toolErr := planChatClaudeTools(c, meta, channelRecord, requestAdaptor, chatRequest, registry != nil); toolErr != nil {
		return toolErr
	}
	if _, _, limited := openai.SelectAllowedTools(callerChoice, nil); limited && len(chatRequest.Tools) == 0 && anthropic.ConvertedWebSearchTool(c) == nil {
		chatRequest.ToolChoice = nil // no allowed tool is left to choose
	}

	// Reserve and settle at the admitted processing tier.
	if err := admitChatServiceTier(c, meta, chatRequest); err != nil {
		return wrapConvertRequestError(err)
	}
	// Refuse an invalid client prompt_cache_options before the reservation;
	// the sanitized value is applied to the serialized provider bytes below.
	if _, _, err := clientPromptCacheControlsFor(c, meta); err != nil {
		return wrapConvertRequestError(err)
	}

	channelModelRatio, channelCompletionRatio := getChannelRatios(c)
	channelModelConfigs := getChannelModelConfigs(c)
	pricingAdaptor := resolvePricingAdaptor(meta)
	modelRatio := pricing.ResolveModelRatioAt(chatRequest.Model, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	completionRatio := pricing.ResolveCompletionRatioAt(chatRequest.Model, channelModelConfigs, channelCompletionRatio, pricingAdaptor, meta.StartTime)
	groupRatio := c.GetFloat64(ctxkey.ChannelRatio)
	ratio := modelRatio * groupRatio

	// Native Google estimation caches its converted body for dispatch. Resolve
	// the omitted output limit before that conversion so it matches admission.
	stampDefaultMaxTokens(meta, chatRequest, channelModelConfigs, pricingAdaptor)
	promptUsage, bizErr := estimatePromptUsage(c, meta, chatRequest)
	if bizErr != nil {
		// The returned error is logged once by the relay outcome at its
		// status-derived level; this DEBUG line only adds admission context.
		lg.Debug("estimatePromptUsage failed",
			zap.String("err_msg", bizErr.Message),
			zap.Int("status_code", bizErr.StatusCode))
		return bizErr
	}
	promptTokens := promptUsage.PromptTokens
	meta.PromptTokens = promptTokens
	promptUsage = loweredProcessingUsage(c, meta, chatRequest, promptUsage)
	// Before the reservation, so the hold covers the output ceiling a
	// Claude-lowered request sends when the client set none.
	applyResponseFallbackClaudeMaxOutput(c, meta, responseAPIRequest, chatRequest, channelModelConfigs, pricingAdaptor, promptTokens)
	preConsumedQuota, bizErr := preConsumeQuota(c, preparedChatQuotaRequest(c, chatRequest), promptUsage, modelRatio, completionRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta)
	if bizErr != nil {
		// The returned error is logged once by the relay outcome at its
		// status-derived level; this DEBUG line only adds admission context.
		lg.Debug("preConsumeQuota failed",
			zap.String("err_msg", bizErr.Message),
			zap.Int("status_code", bizErr.StatusCode))
		return bizErr
	}

	markPreConsumed(c, preConsumedQuota)
	defer billingAuditSafetyNet(c)
	logged := *meta
	logged.IsStream = downstreamStream // the rounds of a tool loop are buffered, its answer is not
	c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(c, &logged, chatRequest.Model, preConsumedQuota))
	var tracker *streaming.QuotaTracker
	if chatRequest.Stream && registry == nil && meta.ChannelType != channeltype.Jina {
		tracker = streaming.NewQuotaTracker(streaming.QuotaTrackerParams{TokenCounter: openai.CountTokenText,
			UserID: meta.UserId, TokenID: meta.TokenId, ChannelID: meta.ChannelId,
			ModelName: chatRequest.Model, PromptTokens: promptTokens, ModelRatio: modelRatio,
			ChannelModelRatio: channelModelRatio, GroupRatio: groupRatio, PreConsumedQuota: preConsumedQuota,
			QuotedQuota:         estimatePreConsumedQuota(chatRequest, promptUsage, modelRatio, completionRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta),
			ChannelModelConfigs: channelModelConfigs, ChannelCompletionRatio: channelCompletionRatio,
			PricingAdaptor: pricingAdaptor, RequestTime: meta.StartTime, Ctx: gmw.Ctx(c),
			ServiceTier: meta.ServiceTier, ResidencyMultiplier: adaptor.ResidencyMultiplier(pricingAdaptor, meta),
			RequestAudio:  meta.RequestAudio,
			FlushInterval: time.Duration(config.StreamingBillingIntervalSec) * time.Second,
		})
		streaming.StoreTracker(c, tracker)
		defer bindStreamingUpstreamContext(c)()

	}
	requestAdaptor.Init(meta)
	if registry != nil {
		c.Set(ctxkey.ResponseRewriteHandler, nil)
		c.Set(ctxkey.ResponseStreamRewriteHandler, nil)
		response, usage, mcpSummary, incrementalCharged, execErr := executeChatMCPToolLoop(c, meta, chatRequest, registry, preConsumedQuota)
		meta.IsStream = downstreamStream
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
			choices := make([]openai_compatible.TextResponseChoice, 0, len(response.Choices))
			for _, choice := range response.Choices {
				choices = append(choices, openai_compatible.TextResponseChoice{
					Index:        choice.Index,
					Message:      choice.Message,
					FinishReason: choice.FinishReason,
				})
			}
			if capture != nil {
				prevWriter := c.Writer
				c.Writer = origWriter
				defer func() {
					c.Writer = prevWriter
				}()
			}
			slimResponse := &openai_compatible.SlimTextResponse{Choices: choices, Usage: response.Usage}
			var renderErr error
			if downstreamStream {
				renderErr = renderChatResponseAsResponseAPIStream(c, http.StatusOK, slimResponse, responseAPIRequest, meta)
			} else {
				renderErr = renderChatResponseAsResponseAPI(c, http.StatusOK, slimResponse, responseAPIRequest, meta)
			}
			if renderErr != nil {
				execErr = openai.ErrorWrapper(renderErr, "response_rewrite_failed", http.StatusInternalServerError)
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
		// Final settlement now owns this reservation, including its log and cost.
		// The deferred safety net must not independently settle the old hold.
		markBillingReconciled(c)
		runPostBillingWithTimeout(detachForBilling(c), "postBilling", lg, postBillingTimeoutInfo{
			userID:              meta.UserId,
			channelID:           meta.ChannelId,
			model:               chatRequest.Model,
			requestID:           requestId,
			startTime:           meta.StartTime,
			estimatedQuota:      func() float64 { return float64(usage.PromptTokens+usage.CompletionTokens) * ratio },
			guardTimeoutLog:     func() bool { return usage != nil },
			logMessage:          "CRITICAL BILLING TIMEOUT",
			includeElapsedField: true,
		}, func(ctx context.Context) {
			quota := postConsumeQuota(ctx, usage, meta, chatRequest, ratio, preConsumedQuota, incrementalCharged, modelRatio, channelModelRatio, groupRatio, false, channelModelConfigs, channelCompletionRatio)
			if requestId != "" {
				if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, quota); err != nil {
					lg.Error("update user request cost failed", zap.Error(err), zap.String("request_id", requestId))
				}
			}
		})
		return execErr
	}

	scopeChatRequestForDestination(c, meta, chatRequest)
	typedTools := tooling.CollectTypedTools(chatRequest.Tools)
	convertedRequest, err := preparedGoogleOrConvertRequest(c, meta, chatRequest, requestAdaptor)
	if err != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "convert_request_failed")
		return wrapConvertRequestError(err)
	}
	convertedRequest = scopeReplayedReasoning(c, meta, sanitizeConvertedChatFields(convertedRequest))
	c.Set(ctxkey.ConvertedRequest, convertedRequest)

	jsonData, err := json.Marshal(convertedRequest)
	if err != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "marshal_converted_request_failed")
		return openai.ErrorWrapper(err, "marshal_converted_request_failed", http.StatusInternalServerError)
	}
	if err := typedTools.Require(jsonData); err != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "convert_request_failed")
		return wrapConvertRequestError(err)
	}
	if jsonData, err = applyClientPromptCacheOptions(c, meta, jsonData); err != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "prompt_cache_options_refused")
		return wrapConvertRequestError(err)
	}
	if jsonData, err = applyAttemptFields(meta, jsonData); err != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "marshal_converted_request_failed")
		return openai.ErrorWrapper(err, "marshal_converted_request_failed", http.StatusInternalServerError)
	}
	recordStatedServiceTier(meta, jsonData)
	requestBody := bytes.NewBuffer(jsonData)

	resp, err := requestAdaptor.DoRequest(c, meta, requestBody)
	if err != nil {
		if !(c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) &&
			retainDeepSeekToolAttempt(c, preConsumedQuota, meta.TokenId, "transport_uncertain")) {
			_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, doRequestRefundReason(err))
		}
		return wrapDoRequestError(err)
	}
	upstreamCapture, receipt := wrapUpstreamResponse(resp), observeAnswerReceipt(resp)
	tooling.ObserveHostedTools(c, meta, resp)
	answer := observeAnswer(meta, resp)

	// Record provisional quota usage for reconciliation
	if requestId := c.GetString(ctxkey.RequestId); requestId != "" {
		quotaId := c.GetInt(ctxkey.Id)
		estimated := estimatePreConsumedQuota(chatRequest, promptUsage, modelRatio, completionRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, meta)
		if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, estimated); err != nil {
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
		recordUpstreamErrorAnswer(c, resp)
		scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "upstream_http_error")
		// Reconcile the provisional request cost like the Chat, Responses and
		// Claude Messages controllers; it previously kept the admission estimate.
		if err := recordZeroCostAfterFailure(c, c.GetInt(ctxkey.Id), c.GetString(ctxkey.RequestId)); err != nil {
			lg.Warn("update user request cost to zero failed", zap.Error(err))
		}
		return RelayErrorHandlerWithContext(c, resp)
	}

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
	if upstreamCapture != nil {
		logUpstreamResponseFromCapture(lg, resp, upstreamCapture, "response_api_fallback")
	} else {
		logUpstreamResponseFromBytes(lg, resp, nil, "response_api_fallback")
	}
	if respErr != nil {
		if usage == nil && tooling.ConservativeDeepSeekToolQuota(c) > 0 {
			usage = &relaymodel.Usage{BillingEstimateReason: "deepseek_tool_response_missing_usage"}
		}
		if usage == nil && (unanswered || tracker == nil || !shouldSkipPreConsumedRefund(c)) {
			if refundClaudeAdmission(c, respErr, preConsumedQuota, meta.TokenId) {
				return respErr
			}
			scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "do_response_failed_without_usage")
			if c.Writer.Written() {
				openai_compatible.FailStreamWithBridge(c, respErr, nil)
			}
			return respErr
		}
	}

	// Apply measured image charges before the tracker enforces the final receipt,
	// so separately priced image tokens are not also funded as text tokens.
	imageChargedBeforeFinalization := usage != nil
	if imageChargedBeforeFinalization {
		applyOutputImageCharges(c, &usage, meta)
	}
	usage, incrementalCharged, respErr := finalizeStreamingUsage(tracker, usage, respErr)
	answer.attach(c, meta, usage) // the tracker estimates the usage of a broken stream
	if respErr != nil {
		openai_compatible.FailStreamWithBridge(c, respErr, usage)
	}

	if !imageChargedBeforeFinalization {
		applyOutputImageCharges(c, &usage, meta)
	}
	applyOutputVideoCharges(c, &usage, meta)
	dropTokenBilledAdvisorCalls(c, channelRecord)
	tooling.ApplyBuiltinToolCharges(c, &usage, meta, channelRecord, requestAdaptor)

	if respErr == nil && capture != nil {
		c.Writer = origWriter
		if !c.GetBool(ctxkey.ResponseRewriteApplied) {
			body := capture.BodyBytes()
			statusCode := capture.StatusCode()
			if len(body) > 0 {
				var slim openai_compatible.SlimTextResponse
				if err := json.Unmarshal(body, &slim); err == nil && len(slim.Choices) > 0 {
					if err := renderChatResponseAsResponseAPI(c, statusCode, &slim, responseAPIRequest, meta); err != nil {
						respErr = openai.ErrorWrapper(err, "response_rewrite_failed", http.StatusInternalServerError)
						goto settleResponseUsage
					}
				} else {
					// The captured body is forwarded as is, so its own headers
					// (e.g. Content-Type) go with it.
					capture.copyHeadersTo(c.Writer.Header())
					if statusCode > 0 {
						c.Writer.WriteHeader(statusCode)
					}
					if len(body) > 0 {
						if _, err := c.Writer.Write(body); err != nil {
							respErr = openai.ErrorWrapper(err, "write_response_body_failed", http.StatusInternalServerError)
							goto settleResponseUsage
						}
					}
					c.Set(ctxkey.ResponseRewriteApplied, true)
				}
			} else if capture.HeaderWritten() {
				capture.copyHeadersTo(c.Writer.Header())
				if statusCode > 0 {
					c.Writer.WriteHeader(statusCode)
				}
				c.Set(ctxkey.ResponseRewriteApplied, true)
			}
		}
	}

settleResponseUsage:
	// Delivery failures do not erase provider work or bypass the final ledger.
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
			true,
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

	// Transfer ownership before the asynchronous write can race the deferred
	// retained-reservation audit and overwrite its final request-cost amount.
	markBillingReconciled(c)
	runPostBillingWithTimeout(detachForBilling(c), "postBilling", lg, postBillingTimeoutInfo{
		userID:              meta.UserId,
		channelID:           meta.ChannelId,
		model:               chatRequest.Model,
		requestID:           requestId,
		startTime:           meta.StartTime,
		estimatedQuota:      func() float64 { return float64(usage.PromptTokens+usage.CompletionTokens) * ratio },
		guardTimeoutLog:     func() bool { return usage != nil },
		logMessage:          "CRITICAL BILLING TIMEOUT",
		includeElapsedField: true,
	}, func(ctx context.Context) {
		quota := postConsumeQuota(ctx, usage, meta, chatRequest, ratio, preConsumedQuota, incrementalCharged, modelRatio, channelModelRatio, groupRatio, false, channelModelConfigs, channelCompletionRatio)
		if requestId != "" {
			if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, quota); err != nil {
				lg.Error("update user request cost failed", zap.Error(err), zap.String("request_id", requestId))
			}
		}
	})

	markResponseSettlement(c, usage, respErr)
	return respErr
}

// pruneResponseOnlyToolsAfterMCPExpansion removes Response API tool definitions that could not be represented as chat function tools after MCP alias expansion.
func pruneResponseOnlyToolsAfterMCPExpansion(request *relaymodel.GeneralOpenAIRequest) []string {
	if request == nil || len(request.Tools) == 0 {
		return nil
	}

	pruned := make([]string, 0)
	kept := make([]relaymodel.Tool, 0, len(request.Tools))
	for _, tool := range request.Tools {
		if tool.Function != nil || openai.LowersToTypedTool(tool.Type) {
			kept = append(kept, tool)
			continue
		}

		toolType := strings.TrimSpace(tool.Type)
		if toolType == "" {
			toolType = "<empty>"
		}
		pruned = append(pruned, toolType)
	}

	if len(pruned) == 0 {
		return nil
	}
	request.Tools = kept
	return pruned
}
