package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	applog "github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/tooling"
)

// RelayResponseAPIHelper handles Response API requests with direct pass-through
func RelayResponseAPIHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	meta := metalib.GetByContext(c)
	if handled, wsErr := maybeHandleResponseAPIWebSocket(c, meta); wsErr != nil {
		return wsErr
	} else if handled {
		return nil
	}
	if err := logClientRequestPayload(c, "response_api"); err != nil {
		return openai.ErrorWrapper(err, "invalid_response_api_request", http.StatusBadRequest)
	}

	var channelRecord *model.Channel
	if channelModel, ok := c.Get(ctxkey.ChannelModel); ok {
		if channel, ok := channelModel.(*model.Channel); ok {
			channelRecord = channel
		}
	}

	// get & validate Response API request
	responseAPIRequest, err := getAndValidateResponseAPIRequest(c)
	if err != nil {
		if errors.Is(err, openai.ErrResponseBackgroundUnsupported) {
			return openai.ErrorWrapper(err, "background_not_supported", http.StatusBadRequest)
		}
		if errors.Is(err, errStateSelectorsMutuallyExclusive) {
			// Mutually exclusive state selectors get the documented state code
			// (Section 6, rows A01/E01) instead of the generic request error.
			return openai.ErrorWrapper(err, codeInvalidStateSelector, http.StatusBadRequest)
		}
		return openai.ErrorWrapper(err, "invalid_response_api_request", http.StatusBadRequest)
	}
	meta.OriginModelName = responseAPIRequest.Model
	meta.ActualModelName = metalib.GetMappedModelName(meta.OriginModelName, meta.ModelMapping)
	metalib.Set2Context(c, meta)
	meta.IsStream = responseAPIRequest.Stream != nil && *responseAPIRequest.Stream
	sanitizeResponseAPIRequest(responseAPIRequest, meta.ChannelType, meta.ActualModelName)
	applyThinkingQueryToResponseRequest(c, responseAPIRequest, meta)
	if normalized, changed := openai.NormalizeToolChoiceForResponse(responseAPIRequest.ToolChoice); changed {
		responseAPIRequest.ToolChoice = normalized
	}

	// Discovery history can introduce tools independently of request.Tools.
	// Admit it before state resolution, quota reservation or provider dispatch.
	if err := validateResponseToolSearchInput(responseAPIRequest.Input); err != nil {
		return openai.ErrorWrapper(err, "tool_billing_not_supported", http.StatusBadRequest)
	}

	requestAdaptor := relay.GetAdaptor(meta.APIType)
	if requestAdaptor == nil {
		return openai.ErrorWrapper(errors.New("invalid api type"), "invalid_api_type", http.StatusBadRequest)
	}

	requestedBuiltins := make(map[string]struct{})
	for _, tool := range responseAPIRequest.Tools {
		if name := tooling.NormalizeBuiltinType(tool.Type); name != "" {
			requestedBuiltins[name] = struct{}{}
		}
	}

	if hasMCP, err := hasMCPBuiltinsInResponseRequest(c, meta, channelRecord, requestAdaptor, responseAPIRequest); err != nil {
		return openai.ErrorWrapper(err, "mcp_tool_registry_failed", http.StatusBadRequest)
	} else if hasMCP {
		lg.Debug("response api request routed through chat fallback for MCP tools",
			zap.String("origin_model", meta.OriginModelName),
			zap.String("actual_model", meta.ActualModelName),
		)
		return relayResponseAPIThroughChat(c, meta, responseAPIRequest)
	}

	// duplicated
	// if reqBody, ok := c.Get(ctxkey.KeyRequestBody); ok {
	// 	lg.Debug("get response api request", zap.ByteString("body", reqBody.([]byte)))
	// }

	// Route channels without native Response API support through the ChatCompletion fallback
	if !supportsNativeResponseAPI(meta) {
		lg.Debug("response api request routed through chat fallback",
			zap.String("origin_model", meta.OriginModelName),
			zap.String("actual_model", meta.ActualModelName),
			zap.Int("channel_type", meta.ChannelType),
		)
		return relayResponseAPIThroughChat(c, meta, responseAPIRequest)
	}

	// Map model name for pass-through: record origin and apply mapped model
	meta.OriginModelName = responseAPIRequest.Model
	responseAPIRequest.Model = metalib.GetMappedModelName(meta.OriginModelName, meta.ModelMapping)
	meta.ActualModelName = responseAPIRequest.Model
	metalib.Set2Context(c, meta)
	c.Set(ctxkey.ConvertedRequest, responseAPIRequest)
	if choiceErr := planAttemptFields(c, meta); choiceErr != nil {
		return choiceErr
	}

	// Resolve a conversation selector under owner scope before the native call. A
	// native provider can never continue a gateway conversation, so the owner's
	// conversation diverts to the hydrating fallback and every other selector
	// fails closed; no conversation ID is ever forwarded upstream.
	if divert, gwErr := resolveNativeConversation(c, meta, responseAPIRequest); gwErr != nil {
		return gwErr
	} else if divert {
		return relayResponseAPIThroughChat(c, meta, responseAPIRequest)
	}
	// Resolve a gateway previous_response_id against provider affinity before the
	// native call (ST-021, Section 5.6 step 4). Same-provider continuations are
	// rewritten to the upstream handle in place; a gateway parent that cannot be
	// honored on this native provider diverts to the hydrating fallback path. Done
	// before pre-consume so a divert bills once, on the path that actually runs.
	if divert, gwErr := resolveNativePreviousResponse(c, meta, responseAPIRequest); gwErr != nil {
		return gwErr
	} else if divert {
		return relayResponseAPIThroughChat(c, meta, responseAPIRequest)
	}
	// Snapshot the pre-call state so the native result can be committed with its
	// upstream handle after completion (ST-021). No-op when the feature is inactive.
	capturePendingStateCommit(c, meta, responseAPIRequest)

	if pruned := tooling.PruneDisallowedResponseBuiltins(responseAPIRequest, meta, channelRecord, requestAdaptor); len(pruned) > 0 {
		for _, name := range pruned {
			delete(requestedBuiltins, name)
		}
		lg.Debug("pruned disallowed response builtins", zap.Strings("tools", pruned), zap.String("model", responseAPIRequest.Model))
	}
	quotes, err := tooling.BuiltinToolQuotes(gmw.Ctx(c), responseAPIRequest.Model, meta, channelRecord, requestAdaptor, requestedBuiltins)
	if err != nil {
		return openai.ErrorWrapper(err, builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	tooling.RecordConservativeDeepSeekTools(c, meta, quotes, nil)
	// Validate every surviving tool, including types unknown to the builtin
	// registry, before reserving quota. The wire boundary repeats the type check.
	hostedPolicy := tooling.HostedToolPolicy{Channel: channelRecord, ChannelType: meta.ChannelType, Provider: requestAdaptor, At: meta.StartTime,
		Residency: adaptor.ModelResidency(requestAdaptor, meta)}
	if code, err := admitNativeResponseTools(gmw.Ctx(c), hostedPolicy, responseAPIRequest.Model, responseAPIRequest.Tools, requestedResponseTools(c)); err != nil {
		return openai.ErrorWrapper(err, code, http.StatusBadRequest)
	}

	// get channel model ratio
	channelModelRatio, channelCompletionRatio := getChannelRatios(c)
	channelModelConfigs := getChannelModelConfigs(c)

	// get model ratio using three-layer pricing system
	pricingAdaptor := resolvePricingAdaptor(meta)
	modelRatio := pricing.ResolveModelRatioAt(responseAPIRequest.Model, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	completionRatio := pricing.ResolveCompletionRatioAt(responseAPIRequest.Model, channelModelConfigs, channelCompletionRatio, pricingAdaptor, meta.StartTime)
	groupRatio := c.GetFloat64(ctxkey.ChannelRatio)

	ratio := modelRatio * groupRatio
	outputRatio := ratio * completionRatio
	backgroundEnabled := responseAPIRequest.Background != nil && *responseAPIRequest.Background

	// A request whose controls decide its price is quoted from and dispatched as
	// the same normalized bytes. Other flat pricing retains its order.
	var preparedBody []byte
	tierConfig, _ := pricing.ResolveModelConfigRatioOnly(responseAPIRequest.Model, channelModelConfigs, pricingAdaptor, meta.StartTime)
	if responseAPIRequest.ServiceTier != nil || promptCacheContractFor(meta, responseAPIRequest.Model).pricedByPreparedRequest(tierConfig) {
		preparedBody, err = prepareResponseTierBody(c, meta, responseAPIRequest, requestAdaptor)
		if err != nil {
			return wrapConvertRequestError(err)
		}
	}

	// pre-consume quota based on estimated input tokens
	promptTokens := getResponseAPIPromptTokens(gmw.Ctx(c), responseAPIRequest)
	meta.PromptTokens = promptTokens
	preConsumedQuota, bizErr := preConsumeResponseAPIQuota(c, responseAPIRequest, promptTokens, ratio, outputRatio, backgroundEnabled, meta, preparedBody)
	if bizErr != nil {
		// The returned error is logged once by the relay outcome at its
		// status-derived level; this DEBUG line only adds admission context.
		lg.Debug("preConsumeResponseAPIQuota failed",
			zap.String("err_msg", bizErr.Message),
			zap.Int("status_code", bizErr.StatusCode))
		return bizErr
	}
	markPreConsumed(c, preConsumedQuota)
	defer billingAuditSafetyNet(c)

	// Record provisional consume log immediately so that every pre-consume has an
	// audit trail, even if post-billing never runs (e.g., handler blocks, panics).
	provisionalLogId := recordProvisionalLog(c, meta, responseAPIRequest.Model, preConsumedQuota)
	c.Set(ctxkey.ProvisionalLogId, provisionalLogId)

	requestAdaptor.Init(meta)

	// get request body - for Response API, we pass through directly without conversion,
	// but ensure mapped model is used in the outgoing JSON
	var requestBody io.Reader
	if len(preparedBody) > 0 {
		requestBody = bytes.NewReader(preparedBody)
	} else {
		requestBody, err = getResponseAPIRequestBody(c, meta, responseAPIRequest, requestAdaptor)
		if err != nil {
			return wrapConvertRequestError(err)
		}
	}

	// for debug
	requestBodyBytes, _ := io.ReadAll(requestBody)
	// Attempt to log outgoing model for diagnostics without printing the entire payload
	var outgoing struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(requestBodyBytes, &outgoing)
	lg.Debug("prepared Response API upstream request",
		zap.String("origin_model", meta.OriginModelName),
		zap.String("mapped_model", meta.ActualModelName),
		zap.String("outgoing_model", outgoing.Model),
	)
	requestBody = bytes.NewBuffer(requestBodyBytes)

	// do request
	resp, err := requestAdaptor.DoRequest(c, meta, requestBody)
	if err != nil {
		// Refund pre-consumed quota since the upstream request failed before any tokens were consumed
		if !(c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) &&
			retainDeepSeekToolAttempt(c, preConsumedQuota, meta.TokenId, "transport_uncertain")) {
			scheduleConservativeRefund(c, preConsumedQuota, c.GetInt(ctxkey.TokenId), doRequestRefundReason(err))
		}
		return wrapDoRequestError(err)
	}
	upstreamCapture, receipt := wrapUpstreamResponse(resp), observeAnswerReceipt(resp)
	tooling.ObserveHostedTools(c, meta, resp)
	answer := observeAnswer(meta, resp)
	// Immediately record a provisional request cost even if pre-consume was skipped (trusted path)
	// using the estimated base quota; reconcile when usage arrives.
	{
		quotaId := c.GetInt(ctxkey.Id)
		requestId := c.GetString(ctxkey.RequestId)
		promptQuota := float64(promptTokens) * ratio
		completionQuota := 0.0
		if responseAPIRequest.MaxOutputTokens != nil {
			completionQuota = float64(*responseAPIRequest.MaxOutputTokens) * outputRatio
		}
		estimated := int64(promptQuota + completionQuota)
		if len(preparedBody) > 0 {
			estimated = max(estimated, preConsumedQuota)
		}
		if estimated <= 0 {
			estimated = preConsumedQuota
		}
		if requestId == "" {
			lg.Warn("request id missing when recording provisional user request cost")
		} else if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, estimated); err != nil {
			lg.Warn("record provisional user request cost failed", zap.Error(err), zap.String("request_id", requestId))
		}
	}

	// Check for HTTP errors. A provider error carrying a usage receipt is paid
	// work: settle it below instead of refunding or replaying the attempt.
	var paidErrorUsage *relaymodel.Usage
	if resp.StatusCode != http.StatusOK {
		paidErrorUsage = paidUpstreamErrorUsage(c, meta, requestAdaptor, resp)
	}
	if paidErrorUsage == nil && resp.StatusCode != http.StatusOK {
		// A provider may have executed paid Search/Fetch before returning an
		// error without final usage. Retain the funded floor and audit it.
		if retainDeepSeekToolAttempt(c, preConsumedQuota, meta.TokenId, "upstream_http_error") {
			return RelayErrorHandlerWithContext(c, resp)
		}
		recordUpstreamErrorAnswer(c, resp)
		scheduleConservativeRefund(c, preConsumedQuota, c.GetInt(ctxkey.TokenId), "upstream_http_error")
		// Reconcile provisional record to 0 since upstream returned error
		quotaId := c.GetInt(ctxkey.Id)
		requestId := c.GetString(ctxkey.RequestId)
		if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, 0); err != nil {
			lg.Warn("update user request cost to zero failed", zap.Error(err))
		}
		return RelayErrorHandlerWithContext(c, resp)
	}

	// do response
	c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
	var usage *relaymodel.Usage
	var respErr *relaymodel.ErrorWithStatusCode
	if paidErrorUsage != nil {
		usage, respErr = paidErrorUsage, RelayErrorHandlerWithContext(c, resp)
	} else if respErr = awaitStreamOpening(c, meta, resp); respErr != nil {
		usage = receipt.recover(c, nil, respErr)
	} else if supportsDeepSeekNativeResponseAPI(meta) {
		// The dedicated DeepSeek adaptor handles Chat Completions responses. V4
		// Flash's native Responses endpoint must retain its SSE/JSON wire format,
		// especially plaintext reasoning items replayed after tool calls.
		if meta.IsStream {
			var responseText string
			respErr, responseText, usage = openai.ResponseAPIDirectStreamHandler(c, resp, meta.Mode)
			usage = openai.CompleteStreamUsage(c, usage, responseText, meta)
			openai.AnnotateResponseStreamUsage(c, usage)
		} else {
			respErr, usage = openai.ResponseAPIDirectHandler(c, resp, meta.PromptTokens, meta.ActualModelName)
		}
	} else {
		usage, respErr = requestAdaptor.DoResponse(c, resp, meta)
		usage = receipt.recover(c, usage, respErr)
	}
	answer.attach(c, meta, usage)
	lg.Debug("response api DoResponse returned",
		append(responseAPIErrorLogFields(usage != nil, respErr),
			zap.String("model", meta.ActualModelName),
			zap.String("request_id", c.GetString(ctxkey.RequestId)),
		)...,
	)
	if upstreamCapture != nil {
		logUpstreamResponseFromCapture(lg, resp, upstreamCapture, "response_api")
	} else {
		logUpstreamResponseFromBytes(lg, resp, nil, "response_api")
	}
	if respErr != nil {
		// Missing usage after provider success cannot establish that a paid
		// DeepSeek tool was not executed. Preserve the admitted charge floor.
		if usage == nil && tooling.ConservativeDeepSeekToolQuota(c) > 0 {
			usage = &relaymodel.Usage{BillingEstimateReason: "deepseek_tool_response_missing_usage"}
		}
		if usage == nil {
			lg.Warn("response api DoResponse failed without usage, refunding pre-consumed quota",
				zap.Int64("pre_consumed_quota", preConsumedQuota),
				zap.String("request_id", c.GetString(ctxkey.RequestId)),
			)
			scheduleConservativeRefund(c, preConsumedQuota, c.GetInt(ctxkey.TokenId), "do_response_failed_without_usage")
			return respErr
		}
		lg.Debug("response api DoResponse failed but usage available, proceeding to billing",
			zap.Int("prompt_tokens", usage.PromptTokens),
			zap.Int("completion_tokens", usage.CompletionTokens),
			zap.String("request_id", c.GetString(ctxkey.RequestId)),
		)
		// Fall through to billing with available usage
	}

	// Commit the native Responses result to gateway state so its upstream id is
	// retrievable over HTTP and can back a same-provider continuation or a
	// stateless-client checkpoint (ST-021). Runs on the same completion fact as
	// billing; no-op when the feature is inactive or store=false.
	commitNativeResponseState(c, meta)

	applyOutputImageCharges(c, &usage, meta)
	applyOutputVideoCharges(c, &usage, meta)
	tooling.ApplyBuiltinToolCharges(c, &usage, meta, channelRecord, requestAdaptor)

	// post-consume quota
	quotaId := c.GetInt(ctxkey.Id)
	requestId := c.GetString(ctxkey.RequestId)

	// Mark billing as reconciled since we are guaranteed to run post-billing.
	// This prevents the deferred billingAuditSafetyNet from firing a false alarm.
	markBillingReconciled(c)

	// detachForBilling hands the goroutine a non-cancelled, c-free context that also
	// carries a snapshot of the request's billing identifiers (request id, provisional
	// log id, trace id, tool summary). postConsumeResponseAPIQuota reads those from the
	// snapshot, so it never dereferences c after gin recycles it.
	runPostBillingWithTimeout(detachForBilling(c), "postBilling", lg, postBillingTimeoutInfo{
		userID:              meta.UserId,
		channelID:           meta.ChannelId,
		model:               responseAPIRequest.Model,
		requestID:           requestId,
		startTime:           meta.StartTime,
		estimatedQuota:      func() float64 { return float64(usage.PromptTokens+usage.CompletionTokens) * ratio },
		guardTimeoutLog:     func() bool { return true },
		logMessage:          "CRITICAL BILLING TIMEOUT",
		includeElapsedField: true,
	}, func(ctx context.Context) {
		quota := postConsumeResponseAPIQuota(ctx, usage, meta, responseAPIRequest, preConsumedQuota, modelRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio)
		// Reconcile request cost with final quota (override provisional pre-consumed value)
		if requestId == "" {
			lg.Warn("request id missing when finalizing user request cost")
		} else if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, quota); err != nil {
			lg.Error("update user request cost failed", zap.Error(err), zap.String("request_id", requestId))
		}
	})

	// A failure observed after the provider receipt (a broken downstream
	// connection, a cancelled client or an interrupted provider stream) has just
	// been settled. Report it, like the other relay helpers, so the relay
	// controller logs and measures the failed attempt instead of recording a
	// success; the settlement marker vetoes a paid cross-channel replay.
	markResponseSettlement(c, usage, respErr)
	return respErr
}

// responseAPIErrorLogFields describes a DoResponse outcome for the DEBUG trace.
// An in-band provider error can carry free-form code, type and param values,
// so they are logged through applog.UntrustedIdentifierFields, which keeps
// vocabulary-shaped values and redacts anything else; the human message is
// logged unless it is flagged as embedding a raw provider body.
//
// Parameters:
//   - hasUsage: whether DoResponse returned usage.
//   - respErr: the DoResponse error, or nil.
//
// Returns:
//   - []zap.Field: the outcome fields.
func responseAPIErrorLogFields(hasUsage bool, respErr *relaymodel.ErrorWithStatusCode) []zap.Field {
	fields := []zap.Field{
		zap.Bool("has_usage", hasUsage),
		zap.Bool("has_error", respErr != nil),
	}
	if respErr == nil {
		return fields
	}
	fields = append(fields, zap.Int("status_code", respErr.StatusCode))
	fields = append(fields, applog.UntrustedIdentifierFields("error_type", string(respErr.Type))...)
	fields = append(fields, applog.UntrustedIdentifierFields("error_code", respErr.Code)...)
	fields = append(fields, applog.UntrustedIdentifierFields("error_param", respErr.Param)...)
	message := respErr.Message
	if respErr.MessageContainsRawBody {
		message = applog.Redact(message)
	}
	return append(fields, zap.String("error_message", message))
}
