package controller

import (
	"bytes"
	"context"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	applog "github.com/Laisky/one-api/common/logger"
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
	if err := admitXAIResponsesOnlyRequest(c, meta); err != nil {
		return openai.ErrorWrapper(err, "invalid_response_api_request", http.StatusBadRequest)
	}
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

	channel, requestAdaptor := attemptChannel(c), relay.GetAdaptor(meta.APIType)
	if requestAdaptor == nil {
		return openai.ErrorWrapper(errors.New("invalid api type"), "invalid_api_type", http.StatusBadRequest)
	}

	requestedBuiltins := make(map[string]struct{})
	for _, tool := range responseAPIRequest.Tools {
		if name := tooling.NormalizeBuiltinType(tool.Type); name != "" {
			requestedBuiltins[name] = struct{}{}
		}
	}

	if hasMCP, err := hasMCPBuiltinsInResponseRequest(c, meta, channel, requestAdaptor, responseAPIRequest); err != nil {
		return openai.ErrorWrapper(err, "mcp_tool_registry_failed", http.StatusBadRequest)
	} else if hasMCP {
		lg.Debug("response api request routed through chat fallback for MCP tools",
			zap.String("origin_model", meta.OriginModelName),
			zap.String("actual_model", meta.ActualModelName),
		)
		return relayResponseAPIThroughChat(c, meta, responseAPIRequest)
	}

	// Route channels without native Response API support through the ChatCompletion fallback
	if !supportsNativeResponseAPI(meta) {
		lg.Debug("response api request routed through chat fallback",
			zap.String("origin_model", meta.OriginModelName),
			zap.String("actual_model", meta.ActualModelName),
			zap.Int("channel_type", meta.ChannelType),
		)
		return relayResponseAPIThroughChat(c, meta, responseAPIRequest)
	}

	responseAPIRequest.Model = meta.ActualModelName
	c.Set(ctxkey.ConvertedRequest, responseAPIRequest)
	if choiceErr := planAttemptFields(c, meta); choiceErr != nil {
		return choiceErr
	}

	// Resolve the state selectors under owner scope before the reservation, so that a turn
	// this provider cannot continue is billed once, by the hydrating fallback that runs it.
	for _, resolve := range []func(*gin.Context, *metalib.Meta, *openai.ResponseAPIRequest) (bool, *relaymodel.ErrorWithStatusCode){
		resolveNativeConversation, resolveNativePreviousResponse,
	} {
		if divert, refusal := resolve(c, meta, responseAPIRequest); refusal != nil {
			return refusal
		} else if divert {
			responseAPIRequest.Model = meta.OriginModelName // the fallback maps it itself
			return relayResponseAPIThroughChat(c, meta, responseAPIRequest)
		}
	}
	// Snapshot the pre-call state so the native result can be committed with its
	// upstream handle after completion (ST-021). No-op when the feature is inactive.
	capturePendingStateCommit(c, meta, responseAPIRequest)

	if pruned := tooling.PruneDisallowedResponseBuiltins(responseAPIRequest, meta, channel, requestAdaptor); len(pruned) > 0 {
		for _, name := range pruned {
			delete(requestedBuiltins, name)
		}
		lg.Debug("pruned disallowed response builtins", zap.Strings("tools", pruned), zap.String("model", responseAPIRequest.Model))
	}
	quotes, err := tooling.BuiltinToolQuotes(gmw.Ctx(c), responseAPIRequest.Model, meta, channel, requestAdaptor, requestedBuiltins)
	if err != nil {
		return openai.ErrorWrapper(err, builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	tooling.RecordConservativeDeepSeekTools(c, meta, quotes, nil)
	// Validate every surviving tool, including types unknown to the builtin
	// registry, before reserving quota. The wire boundary repeats the type check.
	hostedPolicy := tooling.HostedToolPolicy{Channel: channel, ChannelType: meta.ChannelType, Provider: requestAdaptor, At: meta.StartTime,
		Residency: adaptor.ModelResidency(requestAdaptor, meta)}
	if code, err := admitNativeResponseTools(gmw.Ctx(c), hostedPolicy, responseAPIRequest.Model, responseAPIRequest.Tools, requestedResponseTools(c)); err != nil {
		return openai.ErrorWrapper(err, code, http.StatusBadRequest)
	}

	prices := resolveAttemptPrices(c, meta, responseAPIRequest.Model)
	ratio := prices.inputRatio()
	outputRatio := ratio * prices.completionRatio
	background := responseAPIRequest.Background != nil && *responseAPIRequest.Background

	// A request whose controls decide its price is quoted from and dispatched as
	// the same normalized bytes. Other flat pricing retains its order.
	var body []byte
	tierConfig, _ := pricing.ResolveModelConfigRatioOnly(responseAPIRequest.Model, prices.configs, resolvePricingAdaptor(meta), meta.StartTime)
	prepared := responseAPIRequest.ServiceTier != nil || promptCacheContractFor(meta, responseAPIRequest.Model).pricedByPreparedRequest(tierConfig) || xaiBetaIgnoresOutputLimit(meta, responseAPIRequest)
	if prepared {
		if body, err = getResponseAPIRequestBody(c, meta, responseAPIRequest); err != nil {
			return wrapConvertRequestError(errors.Wrap(err, "prepare tiered Responses provider body"))
		}
	}

	promptTokens := getResponseAPIPromptTokens(gmw.Ctx(c), responseAPIRequest)
	meta.PromptTokens = promptTokens
	preConsumedQuota, bizErr := preConsumeResponseAPIQuota(c, responseAPIRequest, promptTokens, ratio, outputRatio, background, meta, body)
	if bizErr != nil {
		logAdmissionFailure(c, "preConsumeResponseAPIQuota", bizErr)
		return bizErr
	}
	markPreConsumed(c, preConsumedQuota)
	defer billingAuditSafetyNet(c)
	c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(c, meta, responseAPIRequest.Model, preConsumedQuota))

	requestAdaptor.Init(meta)
	if !prepared {
		if body, err = getResponseAPIRequestBody(c, meta, responseAPIRequest); err != nil {
			return wrapConvertRequestError(err)
		}
	}
	lg.Debug("prepared Response API upstream request",
		zap.String("origin_model", meta.OriginModelName),
		zap.String("mapped_model", meta.ActualModelName),
	)

	resp, err := requestAdaptor.DoRequest(c, meta, bytes.NewBuffer(body))
	if err != nil {
		settleDispatchFailure(c, preConsumedQuota, meta.TokenId, err)
		return wrapDoRequestError(err)
	}
	upstreamCapture, receipt := wrapUpstreamResponse(resp), observeAnswerReceipt(resp)
	tooling.ObserveHostedTools(c, meta, resp)
	answer := observeAnswer(meta, resp)
	cost := float64(promptTokens) * ratio
	if responseAPIRequest.MaxOutputTokens != nil {
		cost += float64(*responseAPIRequest.MaxOutputTokens) * outputRatio
	}
	estimated := int64(cost)
	if prepared || estimated <= 0 {
		estimated = max(estimated, preConsumedQuota)
	}
	recordRequestCost(c, estimated)

	// A provider error carrying a usage receipt is paid work: settle it below
	// instead of refunding or replaying the attempt.
	var usage *relaymodel.Usage
	var respErr *relaymodel.ErrorWithStatusCode
	if resp.StatusCode != http.StatusOK {
		if usage = paidUpstreamErrorUsage(c, meta, requestAdaptor, resp); usage == nil {
			if releaseRefusedAttempt(c, meta, resp, preConsumedQuota) {
				clearProvisionalCost(c)
			}
			return RelayErrorHandlerWithContext(c, resp)
		}
		respErr = RelayErrorHandlerWithContext(c, resp)
	} else {
		usage, respErr = readNativeResponse(c, meta, requestAdaptor, resp, receipt)
	}
	answer.attach(c, meta, usage)
	lg.Debug("response api DoResponse returned",
		append(responseAPIErrorLogFields(usage != nil, respErr),
			zap.String("model", meta.ActualModelName),
			zap.String("request_id", c.GetString(ctxkey.RequestId)),
		)...,
	)
	logUpstreamResponseFromCapture(lg, resp, upstreamCapture, "response_api")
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
			scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "do_response_failed_without_usage")
			return respErr
		}
		lg.Debug("response api DoResponse failed but usage available, proceeding to billing",
			zap.Int("prompt_tokens", usage.PromptTokens),
			zap.Int("completion_tokens", usage.CompletionTokens),
			zap.String("request_id", c.GetString(ctxkey.RequestId)),
		)
	}

	commitNativeResponseState(c, meta)

	applyOutputImageCharges(c, &usage, meta)
	tooling.ApplyBuiltinToolCharges(c, &usage, meta, channel, requestAdaptor)

	// A failure after the provider receipt (a broken client connection or an
	// interrupted provider stream) is settled and still reported, so the relay
	// controller records the failed attempt and does not replay paid work.
	settleAttempt(c, meta, responseAPIRequest.Model, usage, respErr, prices.tokenEstimate(usage), func(ctx context.Context) int64 {
		return postConsumeResponseAPIQuota(ctx, usage, meta, responseAPIRequest.Model, preConsumedQuota, prices)
	})
	return respErr
}

// readNativeResponse passes a successful provider answer to the client. Parameters: c and
// meta are the attempt, provider reads its answer resp and receipt observes the usage.
// Returns: the usage and the failure, either of which may be nil.
func readNativeResponse(c *gin.Context, meta *metalib.Meta, provider adaptor.Adaptor, resp *http.Response, receipt *answerReceipt) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	if usage, failure := awaitStreamOpening(c, meta, resp, receipt); failure != nil {
		// The client got nothing. Without a usage the retry policy owns the reservation.
		return usage, failure
	}
	if !supportsDeepSeekNativeResponseAPI(meta) {
		usage, failure := provider.DoResponse(c, resp, meta)
		return receipt.recover(c, usage, failure), failure
	}
	// The dedicated DeepSeek adaptor handles Chat Completions responses. V4 Flash's native
	// Responses endpoint must retain its SSE/JSON wire format, especially plaintext
	// reasoning items replayed after tool calls.
	if !meta.IsStream {
		failure, usage := openai.ResponseAPIDirectHandler(c, resp, meta.PromptTokens, meta.ActualModelName)
		return usage, failure
	}
	failure, text, usage := openai.ResponseAPIDirectStreamHandler(c, resp, meta.Mode)
	usage = openai.CompleteStreamUsage(c, usage, text, meta)
	openai.AnnotateResponseStreamUsage(c, usage)
	return usage, failure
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
