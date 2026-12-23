package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/tooling"
)

// ClaudeMessagesRequest is an alias for the model.ClaudeRequest to follow DRY principle
type ClaudeMessagesRequest = relaymodel.ClaudeRequest

// rejectsClaudeThinking reports whether text is Anthropic's refusal of a replayed
// thinking block: its signature is invalid or missing, or belongs to another conversation.
func rejectsClaudeThinking(text string) bool {
	return strings.Contains(text, "Invalid `signature` in `thinking` block") ||
		strings.Contains(text, ".thinking.signature: Field required") ||
		isClaudePreservedThinkingBindingError(text)
}

// shouldRetryClaudeInvalidThinkingSignature reports whether an upstream failure is the
// refusal of a replayed thinking block, which a request without such blocks avoids.
func shouldRetryClaudeInvalidThinkingSignature(statusCode int, responseBody []byte) bool {
	if statusCode != http.StatusBadRequest || len(responseBody) == 0 {
		return false
	}
	if rejectsClaudeThinking(string(responseBody)) {
		return true
	}
	// The body can spell the message with JSON escapes.
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	return json.Unmarshal(responseBody, &envelope) == nil &&
		strings.EqualFold(strings.TrimSpace(envelope.Error.Type), "invalid_request_error") && rejectsClaudeThinking(envelope.Error.Message)
}

// readAndRestoreResponseBody returns the whole body of resp, which stays readable, or an
// error when it cannot be read.
func readAndRestoreResponseBody(resp *http.Response) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.Wrap(err, "read upstream response body")
	}
	if err := resp.Body.Close(); err != nil {
		return nil, errors.Wrap(err, "close upstream response body")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

// RelayClaudeMessagesHelper validates, routes, and bills a Claude Messages
// request through either native pass-through or an adaptor conversion. Response
// errors with usage are returned after final settlement is scheduled.
func RelayClaudeMessagesHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	attempt, failure := newClaudeMessagesAttempt(c)
	if failure == nil {
		failure = attempt.prepare()
	}
	if failure == nil {
		failure = attempt.reserve()
	}
	if failure != nil {
		return failure
	}
	defer billingAuditSafetyNet(c)
	defer settleUnforwardedClaudeReservation(c, attempt.hold, attempt.meta.TokenId)
	c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(c, attempt.meta, attempt.request.Model, attempt.hold))

	usage, failure := attempt.answer()
	if failure != nil && usage == nil {
		return failure // nothing to charge, and answer disposed of the reservation
	}
	return attempt.settle(usage, failure)
}

// claudeMessagesAttempt is one attempt to answer a Claude Messages request on the
// selected channel.
type claudeMessagesAttempt struct {
	c         *gin.Context
	lg        glog.Logger
	meta      *metalib.Meta
	request   *ClaudeMessagesRequest
	provider  adaptor.Adaptor
	converted any // request in the format of provider
	plan      *claudeMCPRoutePlan

	tariff          quotautil.ComputeInput
	ratio           float64 // the quota of one input token for the caller's group
	completionRatio float64
	promptTokens    int
	hold            int64 // the opening reservation
	roundHolds      int64 // what the rounds of a gateway tool loop reserved on top of it
}

// newClaudeMessagesAttempt reads the client's request for the channel in c. A retry reuses
// c, so it first drops what an earlier attempt recorded there. Returns: the attempt with
// the mapped model and its prices, or the refusal of an invalid request.
func newClaudeMessagesAttempt(c *gin.Context) (*claudeMessagesAttempt, *relaymodel.ErrorWithStatusCode) {
	c.Set(ctxkey.ClaudeGeminiImageReceipt, nil)
	c.Set(ctxkey.ConvertedResponseUsage, nil)
	c.Set(ctxkey.GeminiOutputIncomplete, false)
	// Only the adaptor of this attempt may state that it forwards the client's body.
	c.Set(ctxkey.ClaudeDirectPassthrough, false)
	meta := metalib.GetByContext(c)
	if err := logClientRequestPayload(c, "claude_messages"); err != nil {
		return nil, openai.ErrorWrapper(err, "invalid_claude_messages_request", http.StatusBadRequest)
	}
	request, err := getAndValidateClaudeMessagesRequest(c)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "invalid_claude_messages_request", http.StatusBadRequest)
	}
	meta.IsStream = request.Stream != nil && *request.Stream
	meta.OriginModelName, request.Model = request.Model, meta.ActualModelName
	metalib.Set2Context(c, meta)
	if tariffErr := validateNativeNanoImageTariff(c, meta); tariffErr != nil {
		return nil, tariffErr
	}
	if limitErr := validateHeliumGeneration(meta, request.MaxTokens, nil); limitErr != nil {
		return nil, wrapConvertRequestError(limitErr)
	}
	request.CompatibilityModel = anthropic.CompatibilityModel(c, request.Model)
	if err := validateClaudeModelControls(c, request.CompatibilityModel); err != nil {
		return nil, openai.ErrorWrapper(err, "invalid_claude_messages_request", http.StatusBadRequest)
	}
	sanitizeClaudeMessagesRequest(request)
	// A forwarded body keeps its mid-conversation system messages; every rebuilt payload
	// gets them folded into an adjacent turn, which keeps the cacheable system prefix.
	mergeMidArraySystemMessages(request)

	tariff := channelTariff(c, meta, request.Model)
	return &claudeMessagesAttempt{
		c: c, lg: gmw.GetLogger(c), meta: meta, request: request, tariff: tariff,
		ratio:           tariff.ModelRatio * tariff.GroupRatio,
		completionRatio: pricing.ResolveCompletionRatioAt(request.Model, tariff.ChannelModelConfigs, tariff.ChannelCompletionRatio, tariff.PricingAdaptor, meta.StartTime),
	}, nil
}

// validateClaudeModelControls refuses the controls in the client's body that modelName
// does not accept, before anything is reserved. The body itself stays unchanged.
func validateClaudeModelControls(c *gin.Context, modelName string) error {
	if !anthropic.IsClaudeSonnet55(modelName) && !anthropic.IsClaude56(modelName) {
		return nil
	}
	raw, err := common.GetRequestBody(c)
	if err != nil {
		return errors.WithStack(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return errors.WithStack(err)
	}
	if err := anthropic.NormalizeSonnet55Controls(modelName, fields); err != nil {
		return errors.WithStack(err)
	}
	return errors.WithStack(anthropic.NormalizeClaude56Controls(modelName, fields))
}

// convert makes the provider's form of the request, which admission then quotes.
func (a *claudeMessagesAttempt) convert() *relaymodel.ErrorWithStatusCode {
	converted, err := a.provider.ConvertClaudeRequest(a.c, a.request)
	if err != nil {
		return wrapConvertRequestError(err)
	}
	a.converted = scopeReplayedReasoning(a.c, a.meta, sanitizeConvertedChatFields(converted))
	return nil
}

// prepare converts the request, selects the route of its gateway tools, admits its tools
// and counts the prompt that the opening reservation covers. Returns: a refusal.
func (a *claudeMessagesAttempt) prepare() *relaymodel.ErrorWithStatusCode {
	c, meta := a.c, a.meta
	provider := relay.GetAdaptor(meta.APIType)
	if provider == nil {
		return openai.ErrorWrapper(errors.New("invalid api type"), "invalid_api_type", http.StatusBadRequest)
	}
	a.provider = adaptorForServerTools(meta, provider, claudeDeclaresServerTool(a.request))
	a.provider.Init(meta)
	if pricingErr := validateClaudeRequestPricing(c, meta, a.provider); pricingErr != nil {
		return pricingErr
	}
	if failure := a.convert(); failure != nil {
		return failure
	}
	if choiceErr := planAttemptFields(c, meta); choiceErr != nil {
		return choiceErr
	}

	// Planning changes the declared tools of the request in place.
	declared, declaredConversion := *a.request, a.converted
	declared.Tools = slices.Clone(a.request.Tools)
	var failure *relaymodel.ErrorWithStatusCode
	if a.plan, failure = planClaudeMCPRoute(c, meta, a.request, a.provider); failure != nil {
		return failure
	}
	if a.plan.native != nil || (a.plan.registry != nil && hasToolSearchInClaudeRequest(&declared)) {
		// The provider's own validation and the media estimate must see the added tools.
		if failure = a.convert(); failure != nil {
			return failure
		}
	}
	if failure = a.admitTools(); failure != nil {
		return failure
	}
	quoted, quotedConversion := a.request, a.converted
	if a.plan.native != nil {
		// Every round of a native loop funds the definitions of the gateway's tools itself.
		quoted, quotedConversion = &declared, declaredConversion
	}
	promptTokens, err := preparedClaudePromptTokensForChannel(c, meta, quoted, quotedConversion)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_claude_prompt_quote", nativeGooglePromptErrorStatus(meta, quotedConversion, err))
	}
	a.promptTokens, meta.PromptTokens = promptTokens, promptTokens
	c.Set(ctxkey.ConvertedRequest, a.converted)
	return nil
}

// admitTools applies the tool policy to what the client declared and to every built-in
// tool that a conversion added. A loop that runs as Chat is judged by the endpoint of its
// rounds, which can differ from the one of the Messages route. Returns: a refusal.
func (a *claudeMessagesAttempt) admitTools() *relaymodel.ErrorWithStatusCode {
	meta := a.meta
	if a.plan.registry != nil {
		rounds := *meta
		rounds.Mode, rounds.IsStream = relaymode.ChatCompletions, false
		meta = &rounds
	}
	if failure := admitClaudeMessagesTools(a.c, meta, a.plan); failure != nil {
		return failure
	}
	if failure := admitConvertedClaudeBuiltins(a.c, meta, a.converted, a.provider); failure != nil {
		return failure
	}
	if a.plan.registry == nil {
		return nil
	}
	return admitMCPConvertedChatBuiltins(a.c, meta, a.plan.request, a.provider)
}

// reserve holds the quota of the request. Returns: a refusal, which holds nothing.
func (a *claudeMessagesAttempt) reserve() *relaymodel.ErrorWithStatusCode {
	hold, failure := preConsumeClaudeMessagesQuota(a.c, a.request, a.promptTokens, a.ratio, a.completionRatio, a.meta)
	if failure != nil {
		// The relay outcome logs the failure at the level of its status.
		a.lg.Debug("preConsumeClaudeMessagesQuota failed",
			zap.Int("status_code", failure.StatusCode), zap.String("err_msg", failure.Message))
		return failure
	}
	a.hold = hold
	markPreConsumed(a.c, hold)
	return nil
}

// answer gets the provider's answer and sends it to the client. Returns: the usage to
// settle and the failure of the attempt. A failure without a usage has disposed of the
// reservation, or left it to settleUnforwardedClaudeReservation.
func (a *claudeMessagesAttempt) answer() (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	if a.plan.native != nil || a.plan.registry != nil {
		return a.runGatewayTools()
	}
	body, failure := a.providerBody()
	if failure != nil {
		return nil, failure
	}
	answer, err := a.send(body)
	if err != nil {
		return nil, wrapDoRequestError(err)
	}
	a.recordProvisionalCost()
	if claudeUpstreamFailed(a.meta, answer.resp) && a.c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		if replay := claudeReplayWithoutThinking(a.c, answer.resp, a.request, body); replay != nil {
			a.c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false) // the refused request cost nothing
			if answer, err = a.send(replay); err != nil {
				return nil, openai.ErrorWrapper(err, "retry_claude_request_failed", http.StatusInternalServerError)
			}
		}
	}
	if claudeUpstreamFailed(a.meta, answer.resp) {
		return a.refused(answer.resp)
	}
	return a.relay(answer)
}

// runGatewayTools answers in rounds, between which the gateway runs the MCP tools that the
// model called. Its results are those of answer.
func (a *claudeMessagesAttempt) runGatewayTools() (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	c, meta := a.c, a.meta
	var (
		message *anthropic.Response
		chat    *openai.TextResponse
		usage   *relaymodel.Usage
		summary *model.ToolUsageSummary
		failure *relaymodel.ErrorWithStatusCode
	)
	reason := "mcp_tool_loop_failed"
	if a.plan.native != nil {
		reason = "tool_search_mcp_loop_failed"
		message, usage, summary, a.roundHolds, failure = a.plan.runNative(c, meta, a.request, a.provider, a.hold)
	} else {
		chat, usage, summary, a.roundHolds, failure = a.plan.runChat(c, meta, a.hold)
	}
	if failure != nil && usage == nil {
		releaseUnpaidLoopHold(gmw.Ctx(c), c, failure, a.hold, a.roundHolds, meta.TokenId, reason)
		return nil, failure
	}
	recordMCPSummary(c, summary)
	switch {
	case failure != nil:
	case chat != nil:
		failure = renderClaudeMessagesFromChatResponse(c, chat, meta.IsStream)
	default:
		if err := writeClaudeResponse(c, message, meta.ActualModelName, meta.IsStream); err != nil {
			failure = openai.ErrorWrapper(err, "write_tool_search_response_failed", http.StatusInternalServerError)
		}
	}
	return usage, failure
}

// providerBody returns the request body for the provider: the client's own body with the
// mapped model when the adaptor forwards it, and the converted request otherwise.
func (a *claudeMessagesAttempt) providerBody() ([]byte, *relaymodel.ErrorWithStatusCode) {
	a.lg.Debug("prepared Claude upstream request",
		zap.Bool("passthrough", a.c.GetBool(ctxkey.ClaudeDirectPassthrough)),
		zap.String("origin_model", a.meta.OriginModelName),
		zap.String("mapped_model", a.meta.ActualModelName))
	if a.c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		raw, err := common.GetRequestBody(a.c)
		if err != nil {
			return nil, openai.ErrorWrapper(err, "get_original_body_failed", http.StatusInternalServerError)
		}
		body, stats, err := rewriteAndSanitizeClaudeRequestBody(raw, a.request)
		if err == nil {
			body, err = applyModelChoice(a.meta, body)
		}
		if err != nil {
			return nil, openai.ErrorWrapper(err, "rewrite_sanitize_claude_body_failed", http.StatusInternalServerError)
		}
		if stats.RemovedThinkingBlocks > 0 || stats.RemovedProviderMetadata > 0 {
			a.lg.Debug("removed blocks that Claude refuses from the forwarded history",
				zap.Int("removed_unsigned_thinking_blocks", stats.RemovedThinkingBlocks),
				zap.Strings("removed_unsigned_thinking_locations", stats.Locations),
				zap.Int("removed_empty_assistant_messages", stats.RemovedAssistantMessages),
				zap.Int("removed_provider_metadata", stats.RemovedProviderMetadata))
		}
		return body, nil
	}
	body, err := json.Marshal(a.converted)
	if err == nil {
		body, err = applyAttemptFields(a.meta, body)
	}
	if err != nil {
		return nil, openai.ErrorWrapper(err, "marshal_request_failed", http.StatusInternalServerError)
	}
	// A Responses upstream that knows an exact prefix of the transcript gets the rest only.
	if delta, matched := matchClaudeCheckpoint(a.c, a.meta, a.request); matched {
		return delta, nil
	}
	return body, nil
}

// claudeUpstreamAnswer is the provider's answer with the observers of its body. resp and
// all of them are nil for an SDK, which answers while DoResponse runs.
type claudeUpstreamAnswer struct {
	resp    *http.Response
	receipt *answerReceipt
	capture *loggingReadCloser
	models  *answerObserver
}

// send sends body to the provider. An error has disposed of the reservation when the
// request may have been forwarded; otherwise settleUnforwardedClaudeReservation refunds it.
func (a *claudeMessagesAttempt) send(body []byte) (claudeUpstreamAnswer, error) {
	resp, err := a.provider.DoRequest(a.c, a.meta, bytes.NewReader(body))
	if err != nil {
		if a.c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) {
			settleDispatchFailure(a.c, a.hold, a.meta.TokenId, err)
		}
		return claudeUpstreamAnswer{}, errors.WithStack(err)
	}
	answer := claudeUpstreamAnswer{resp: resp, receipt: observeAnswerReceipt(resp), capture: wrapUpstreamResponse(resp)}
	tooling.ObserveHostedTools(a.c, a.meta, resp)
	answer.models = observeAnswer(a.meta, resp)
	return answer, nil
}

// recordProvisionalCost records the estimate as the cost of the request until the
// settlement, also for a trusted caller without a reservation.
func (a *claudeMessagesAttempt) recordProvisionalCost() {
	estimate := float64(a.promptTokens) * a.ratio
	if a.request.MaxTokens > 0 {
		estimate += float64(a.request.MaxTokens) * a.ratio * a.completionRatio
	}
	// The reservation also covers the requested processing and other models.
	if cost := max(int64(estimate), a.hold); cost > 0 {
		if err := model.UpdateUserRequestCostQuotaByRequestID(a.c.GetInt(ctxkey.Id), a.c.GetString(ctxkey.RequestId), cost); err != nil {
			a.lg.Warn("record provisional user request cost failed", zap.Error(err))
		}
	}
}

// refused handles an error answer of the provider. Returns: the client's error, with the
// usage of an answer that states paid work, which is settled instead of refunded.
func (a *claudeMessagesAttempt) refused(resp *http.Response) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	c := a.c
	paid := paidUpstreamErrorUsage(c, a.meta, a.provider, resp)
	if paid == nil && !retainDeepSeekToolAttempt(c, a.hold, a.meta.TokenId, "upstream_http_error") {
		recordUpstreamErrorAnswer(c, resp)
		scheduleConservativeRefund(c, a.hold, a.meta.TokenId, "upstream_http_error")
		if err := model.UpdateUserRequestCostQuotaByRequestID(c.GetInt(ctxkey.Id), c.GetString(ctxkey.RequestId), 0); err != nil {
			a.lg.Warn("update user request cost to zero failed", zap.Error(err))
		}
	}
	var native *anthropic.NativeErrorResponse
	if c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		native = anthropic.PrepareNativeErrorResponse(resp)
	}
	failure := RelayErrorHandlerWithContext(c, resp)
	anthropic.RetainNativeErrorResponse(c, native, failure)
	return paid, failure
}

// relay sends a success answer to the client in the Messages format. Its results are
// those of answer.
func (a *claudeMessagesAttempt) relay(answer claudeUpstreamAnswer) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	c, meta := a.c, a.meta
	c.Set(ctxkey.ClaudeMessagesNative, true)
	usage, failure := awaitStreamOpening(c, meta, answer.resp, answer.receipt)
	switch {
	case failure != nil: // the client got nothing
	case answer.resp != nil && c.GetBool(ctxkey.ClaudeDirectPassthrough):
		usage, failure = a.forward(answer.resp)
	default:
		c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
		usage, failure = a.provider.DoResponse(c, answer.resp, meta)
	}
	usage = openai_compatible.CompleteDeliveredUsage(c, usage)
	usage = answer.receipt.recover(c, usage, failure)
	if answer.capture != nil {
		logUpstreamResponseFromCapture(a.lg, answer.resp, answer.capture, "claude_messages")
	} else {
		logUpstreamResponseFromBytes(a.lg, answer.resp, nil, "claude_messages")
	}
	if failure == nil {
		recordClaudeCheckpoint(c, meta, a.request)
	}
	if failure == nil && usage == nil {
		// The adaptor converted the answer without sending it, or left it as it is.
		if converted, exists := c.Get(ctxkey.ConvertedResponse); exists {
			usage, failure = a.deliver(converted.(*http.Response), answer.receipt)
		} else {
			usage, failure = a.forward(answer.resp)
		}
	}
	answer.models.attach(c, meta, usage)
	if failure == nil {
		return usage, nil
	}
	a.lg.Error("Claude native response handler failed", zap.Int("status_code", failure.StatusCode), zap.Error(failure.RawError))
	if usage == nil && !refundClaudeAdmission(c, failure, a.hold, meta.TokenId) {
		scheduleConservativeRefund(c, a.hold, meta.TokenId, "do_response_failed_without_usage")
	}
	return usage, failure
}

// forward sends an answer in the Messages format to the client as the provider wrote it.
func (a *claudeMessagesAttempt) forward(resp *http.Response) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	if a.meta.IsStream {
		failure, usage := anthropic.ClaudeNativeStreamHandler(a.c, resp)
		return usage, failure
	}
	failure, usage := anthropic.ClaudeNativeHandler(a.c, resp, a.promptTokens, a.meta.ActualModelName)
	return usage, failure
}

// deliver sends an answer that the adaptor converted to the client. Parameters: converted
// is the Messages answer and receipt observed the provider's own. Its results are those of
// answer.
func (a *claudeMessagesAttempt) deliver(converted *http.Response, receipt *answerReceipt) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	c, modelName := a.c, a.meta.ActualModelName
	body, err := io.ReadAll(converted.Body)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "read_converted_response_failed", http.StatusInternalServerError)
	}
	contentType := converted.Header.Get("Content-Type")
	if !usableConvertedMessage(contentType, body) {
		failure := openai.ErrorWrapper(errors.New("the provider's success answer holds no message"), "unusable_upstream_response", http.StatusBadGateway)
		return receipt.recover(c, nil, failure), failure
	}
	for name, values := range converted.Header {
		c.Header(name, values[0])
	}
	c.Status(converted.StatusCode)
	var failure *relaymodel.ErrorWithStatusCode
	if images := claudeImageReceipt(c); images == nil {
		c.Data(converted.StatusCode, contentType, body)
	} else if err := writeClaudeGeminiOutput(c, body, images); err != nil {
		failure = openai.ErrorWrapper(err, "write_converted_response_failed", http.StatusInternalServerError)
	}
	// The body reports Anthropic counters, whose input excludes the cached tokens. A
	// receipt with the provider's own counters is therefore the better evidence.
	if usage := convertedResponseBillingUsage(c); usage != nil {
		return completeConvertedClaudeUsage(usage, body, a.promptTokens, modelName), failure
	}
	return convertedClaudeBodyUsage(a.lg, body, contentType, a.promptTokens, modelName), failure
}

// settle charges usage in the background and marks the attempt as settled. Parameters:
// respErr is the error of an attempt that did paid work, or nil. Returns: respErr, which
// the caller still has to report.
func (a *claudeMessagesAttempt) settle(usage *relaymodel.Usage, respErr *relaymodel.ErrorWithStatusCode) *relaymodel.ErrorWithStatusCode {
	c, lg, meta, request, tariff := a.c, a.lg, a.meta, a.request, a.tariff
	ratio, hold, roundHolds := a.ratio, a.hold, a.roundHolds // the settlement must not keep c
	applyNativeGoogleUsageEvidence(c, usage)
	if images := claudeImageReceipt(c); images != nil {
		if usage != nil {
			usage.CandidateImageTokens = images.CandidateImageTokens
		}
		applyOutputImageCharges(c, &usage, meta)
	}
	applyClaudeServerToolCharges(c, &usage, meta, a.provider)

	userID, requestID, traceID := c.GetInt(ctxkey.Id), c.GetString(ctxkey.RequestId), tracing.GetTraceID(c)
	markBillingReconciled(c)
	runPostBillingWithTimeout(detachForBilling(c), "postBilling", lg, postBillingTimeoutInfo{
		userID:              meta.UserId,
		channelID:           meta.ChannelId,
		model:               request.Model,
		requestID:           requestID,
		startTime:           meta.StartTime,
		estimatedQuota:      func() float64 { return float64(usage.PromptTokens+usage.CompletionTokens) * ratio },
		guardTimeoutLog:     func() bool { return true },
		logMessage:          "CRITICAL BILLING TIMEOUT",
		includeElapsedField: true,
	}, func(ctx context.Context) {
		quota := postConsumeClaudeMessagesQuotaWithTraceID(ctx, requestID, traceID, usage, meta, request, ratio, hold, roundHolds,
			tariff.ModelRatio, tariff.ChannelModelRatio, tariff.GroupRatio, tariff.ChannelModelConfigs, tariff.ChannelCompletionRatio)
		// The final cost replaces the provisional one, also when it is zero.
		if requestID != "" {
			if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, quota); err != nil {
				lg.Error("update user request cost failed", zap.Error(err))
			}
		}
	})
	markResponseSettlement(c, usage, respErr)
	return respErr
}

// claudeImageReceipt returns the images of a converted Gemini answer, or nil.
func claudeImageReceipt(c *gin.Context) *relaymodel.ClaudeImageReceipt {
	stored, _ := c.Get(ctxkey.ClaudeGeminiImageReceipt)
	receipt, _ := stored.(*relaymodel.ClaudeImageReceipt)
	return receipt
}

// convertedResponseBillingUsage returns the authoritative OpenAI-semantics
// usage receipt a converting adaptor recorded for this attempt's converted
// Claude response (ctxkey.ConvertedResponseUsage). Parameters: c is the request
// context. Returns: a copy of the receipt, or nil when none was recorded.
func convertedResponseBillingUsage(c *gin.Context) *relaymodel.Usage {
	raw, ok := c.Get(ctxkey.ConvertedResponseUsage)
	if !ok {
		return nil
	}
	receipt, valid := raw.(*relaymodel.Usage)
	if !valid || receipt == nil {
		return nil
	}
	settled := *receipt
	return &settled
}
