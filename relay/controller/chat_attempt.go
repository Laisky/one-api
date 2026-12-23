package controller

import (
	"context"
	"io"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/streaming"
	"github.com/Laisky/one-api/relay/tooling"
)

// chatAttempt is one provider attempt at a request in Chat form, from its reservation
// to its settlement. Chat Completions requests and Responses requests lowered to Chat
// share it; they differ in how they build the provider body and render the answer.
type chatAttempt struct {
	c *gin.Context
	// ctx is the request's own context: track gives c one that the tracker cancels.
	ctx     context.Context
	meta    *metalib.Meta
	request *relaymodel.GeneralOpenAIRequest
	adaptor adaptor.Adaptor
	channel *model.Channel
	prices  attemptPrices
	// promptUsage is the estimated prompt that the reservation prices.
	promptUsage *relaymodel.Usage
	// clientStream reports whether the client streams. The rounds of a tool loop are
	// buffered even then.
	clientStream      bool
	systemPromptReset bool
	// label names the client's API in the log of the provider's response.
	label string

	reserved int64
	tracker  *streaming.QuotaTracker
	answer   *answerObserver
	// unanswered reports that the client got no part of the answer.
	unanswered bool
}

// reserve holds the quota of the attempt and records its provisional log. The caller
// then defers billingAuditSafetyNet. It returns the refusal of the reservation.
func (a *chatAttempt) reserve() *relaymodel.ErrorWithStatusCode {
	reserved, bizErr := preConsumeQuota(a.c, preparedChatQuotaRequest(a.c, a.request), a.promptUsage, a.prices, a.meta)
	if bizErr != nil {
		logAdmissionFailure(a.c, "preConsumeQuota", bizErr)
		return bizErr
	}
	a.reserved = reserved
	markPreConsumed(a.c, reserved)
	logged := *a.meta
	logged.IsStream = a.clientStream
	a.c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(a.c, &logged, a.request.Model, reserved))
	return nil
}

// track meters a provider stream while it arrives and binds its cancellation to the
// attempt. Jina has its own full-reservation contract. Parameter quote prices the
// request for the floor of a stream that ends without usage. It returns the cleanup
// to defer.
func (a *chatAttempt) track(quote func() int64) func() {
	if !a.request.Stream || a.meta.ChannelType == channeltype.Jina {
		return func() {}
	}
	input := a.prices.computeInput(a.meta, a.request.Model, nil)
	a.tracker = streaming.NewQuotaTracker(streaming.QuotaTrackerParams{
		TokenCounter:           openai.CountTokenText,
		UserID:                 a.meta.UserId,
		TokenID:                a.meta.TokenId,
		ChannelID:              a.meta.ChannelId,
		ModelName:              input.ModelName,
		PromptTokens:           a.promptUsage.PromptTokens,
		ModelRatio:             input.ModelRatio,
		ChannelModelRatio:      input.ChannelModelRatio,
		GroupRatio:             input.GroupRatio,
		PreConsumedQuota:       a.reserved,
		QuotedQuota:            quote(),
		ChannelModelConfigs:    input.ChannelModelConfigs,
		ChannelCompletionRatio: input.ChannelCompletionRatio,
		PricingAdaptor:         input.PricingAdaptor,
		RequestTime:            input.RequestTime,
		ServiceTier:            input.ServiceTier,
		ResidencyMultiplier:    input.ResidencyMultiplier,
		RequestAudio:           input.RequestAudio,
		FlushInterval:          time.Duration(config.StreamingBillingIntervalSec) * time.Second,
		Ctx:                    a.ctx,
	})
	streaming.StoreTracker(a.c, a.tracker)
	return bindStreamingUpstreamContext(a.c)
}

// estimate quotes the request as the client sent it, before any conversion.
func (a *chatAttempt) estimate() int64 {
	return estimatePreConsumedQuota(a.request, a.promptUsage, a.prices, a.meta, a.request)
}

// runToolLoop answers the request with rounds of the gateway's tools and settles them
// together. Parameters: registry holds the tools and deliver writes the final answer
// to the client. It returns the failure to report.
func (a *chatAttempt) runToolLoop(registry *mcpToolRegistry, deliver func(*openai.TextResponse) *relaymodel.ErrorWithStatusCode) *relaymodel.ErrorWithStatusCode {
	response, usage, summary, charged, loopErr := executeChatMCPToolLoop(a.c, a.meta, a.request, registry, a.reserved)
	a.meta.IsStream = a.clientStream
	metalib.Set2Context(a.c, a.meta)
	if loopErr != nil && usage == nil {
		releaseUnpaidLoopHold(a.ctx, a.c, loopErr, a.reserved, charged, a.meta.TokenId, "mcp_tool_loop_failed")
		return loopErr
	}
	applyOutputImageCharges(a.c, &usage, a.meta)
	tooling.ApplyBuiltinToolCharges(a.c, &usage, a.meta, a.channel, a.adaptor)
	recordMCPSummary(a.c, summary)
	if loopErr == nil {
		loopErr = deliver(response)
	}
	a.settle(usage, charged, loopErr, loopErr == nil)
	return loopErr
}

// exchange sends the provider body and delivers the answer to the client. It returns
// the usage to settle and the failure to report. done reports an attempt without
// anything to settle: its reservation is already refunded or retained.
func (a *chatAttempt) exchange(body io.Reader) (usage *relaymodel.Usage, respErr *relaymodel.ErrorWithStatusCode, done bool) {
	c, meta := a.c, a.meta
	resp, err := a.adaptor.DoRequest(c, meta, body)
	if err != nil {
		settleDispatchFailure(c, a.reserved, meta.TokenId, err)
		return nil, wrapDoRequestError(err), true
	}
	upstreamCapture, receipt := wrapUpstreamResponse(resp), observeAnswerReceipt(resp)
	tooling.ObserveHostedTools(c, meta, resp)
	a.answer = observeAnswer(meta, resp)
	recordProvisionalCost(c, a.estimate())

	if isErrorHappened(meta, resp) {
		// An error that carries a usage receipt is paid work: it is settled like any
		// errored response with usage instead of refunded or replayed.
		if usage = paidUpstreamErrorUsage(c, meta, a.adaptor, resp); usage == nil {
			usage = receipt.peek(c, resp)
		}
		if usage == nil {
			if releaseRefusedAttempt(c, meta, resp, a.reserved) {
				clearProvisionalCost(c)
			}
			return nil, RelayErrorHandlerWithContext(c, resp), true
		}
		respErr = RelayErrorHandlerWithContext(c, resp)
	} else if usage, respErr = awaitStreamOpening(c, meta, resp, receipt); respErr != nil {
		a.unanswered = true
	} else {
		usage, respErr = a.adaptor.DoResponse(c, resp, meta)
		usage = openai_compatible.CompleteDeliveredUsage(c, usage)
		usage = receipt.recover(c, usage, respErr)
	}
	a.answer.attach(c, meta, usage)
	applyNativeGoogleUsageEvidence(c, usage)
	applyEmbeddingInputEvidence(c, meta, usage)
	logUpstreamResponseFromCapture(gmw.GetLogger(c), resp, upstreamCapture, a.label)

	if respErr == nil || usage != nil {
		return usage, respErr, false
	}
	if tooling.ConservativeDeepSeekToolQuota(c) > 0 {
		return &relaymodel.Usage{BillingEstimateReason: "deepseek_tool_response_missing_usage"}, respErr, false
	}
	if !a.unanswered && a.tracker != nil && shouldSkipPreConsumedRefund(c) {
		return nil, respErr, false // the tracker estimates the usage of a broken stream
	}
	const reason = "do_response_failed_without_usage"
	switch {
	case refundClaudeAdmission(c, respErr, a.reserved, meta.TokenId):
	case meta.ResponseAPIFallback:
		scheduleConservativeRefund(c, a.reserved, meta.TokenId, reason)
		if c.Writer.Written() {
			openai_compatible.FailStreamWithBridge(c, respErr, nil)
		}
	default:
		_ = returnPreConsumedQuotaConservative(a.ctx, c, a.reserved, meta.TokenId, reason)
	}
	return nil, respErr, true
}

// finalize closes the metering of the answer and adds the media and tools that are
// priced separately. Parameters: usage and respErr are the outcome of exchange. It
// returns the usage to settle, what the tracker already charged and the failure to
// report. A failure to enforce the balance stops future work but keeps the receipt of
// work already bought.
func (a *chatAttempt) finalize(usage *relaymodel.Usage, respErr *relaymodel.ErrorWithStatusCode) (*relaymodel.Usage, int64, *relaymodel.ErrorWithStatusCode) {
	c, meta := a.c, a.meta
	// Measured images are charged first, so the tracker does not also fund their
	// separately priced tokens as text.
	measured := usage != nil
	if measured {
		applyOutputImageCharges(c, &usage, meta)
	}
	usage, charged, respErr := finalizeStreamingUsage(a.tracker, usage, respErr)
	a.answer.attach(c, meta, usage)
	// A client that received nothing gets an error status instead of a failed stream.
	if respErr != nil && (!a.unanswered || c.Writer.Written()) {
		openai_compatible.FailStreamWithBridge(c, respErr, usage)
	}
	if !measured {
		applyOutputImageCharges(c, &usage, meta)
	}
	dropTokenBilledAdvisorCalls(c, a.channel)
	tooling.ApplyBuiltinToolCharges(c, &usage, meta, a.channel, a.adaptor)
	return usage, charged, respErr
}

// settle measures the attempt and charges it after the response. Parameters: usage and
// respErr are its outcome, charged is what a stream or tool loop charged on top of the
// reservation and success is the outcome the metrics record.
func (a *chatAttempt) settle(usage *relaymodel.Usage, charged int64, respErr *relaymodel.ErrorWithStatusCode, success bool) {
	recordRelayUsage(a.c, a.meta, usage, success)
	// The charge runs after gin recycled the context, so it captures values only.
	meta, request, reserved, reset, prices := a.meta, a.request, a.reserved, a.systemPromptReset, a.prices
	settleAttempt(a.c, meta, request.Model, usage, respErr, prices.tokenEstimate(usage), func(ctx context.Context) int64 {
		return postConsumeQuota(ctx, usage, meta, request, reserved, charged, reset, prices)
	})
}
