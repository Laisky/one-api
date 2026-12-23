package controller

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// maybeHandleResponseAPIWebSocket handles websocket upgrades for /v1/responses.
// When the client connects via WebSocket, this function handles the full lifecycle
// including pre-consume quota, WS proxy, and post-billing reconciliation.
//
// Parameters:
//   - c: request context.
//   - meta: relay metadata resolved from middleware.
//
// Returns:
//   - bool: true when this request was a websocket upgrade and has been handled.
//   - *relaymodel.ErrorWithStatusCode: business error when websocket handling fails.
func maybeHandleResponseAPIWebSocket(c *gin.Context, meta *metalib.Meta) (bool, *relaymodel.ErrorWithStatusCode) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		return false, nil
	}

	if meta == nil {
		return true, openai.ErrorWrapper(errors.New("missing relay meta"), "invalid_meta", http.StatusBadRequest)
	}

	if meta.ChannelType != channeltype.OpenAI {
		return true, openai.ErrorWrapper(
			errors.New("response websocket is only supported for OpenAI channels"),
			"response_websocket_only_supported_for_openai_channel",
			http.StatusBadRequest,
		)
	}

	if !supportsNativeResponseAPI(meta) {
		return true, openai.ErrorWrapper(
			errors.New("response websocket is not supported for this channel"),
			"response_websocket_not_supported_for_channel",
			http.StatusBadRequest,
		)
	}

	// Refuse a connection that is not bound to a model. Without a bound model the
	// per-event WS guard skips enforcement (the guard's backward-compat
	// branch), which would let a client send response.create events with
	// any model and still be billed at whatever default the channel
	// resolves to. The model comes from `?model=` or, when the handshake has
	// none, from the first response.create event, which the relay reads before
	// it chooses this channel. Billing is therefore always pinned for the
	// lifetime of the WS connection.
	if strings.TrimSpace(meta.ActualModelName) == "" {
		return true, openai.ErrorWrapper(
			errors.New("a response websocket needs a model in its first response.create event or in the `model` query parameter so billing can be pinned"),
			"response_websocket_missing_model_query",
			http.StatusBadRequest,
		)
	}

	lg := gmw.GetLogger(c)

	prices := resolveAttemptPrices(c, meta, meta.ActualModelName)
	ratio := prices.inputRatio()

	// The handshake carries no request, so its hold assumes a typical one.
	estimatedPromptTokens := config.PreconsumeTokenForBackgroundRequest
	if estimatedPromptTokens <= 0 {
		estimatedPromptTokens = 2000
	}
	meta.PromptTokens = estimatedPromptTokens
	preConsumedQuota, bizErr := preConsumeResponseAPIQuota(c, responseWebSocketHandshakeTierRequest(meta, prices),
		estimatedPromptTokens, ratio, ratio*prices.completionRatio, false, meta, nil)
	if bizErr != nil {
		lg.Warn("preConsumeResponseAPIQuota failed for websocket",
			zap.Error(bizErr.RawError),
			zap.Int("status_code", bizErr.StatusCode))
		return true, bizErr
	}
	markPreConsumed(c, preConsumedQuota)
	defer billingAuditSafetyNet(c)

	c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(c, meta, userVisibleModelName(meta, meta.ActualModelName), preConsumedQuota))

	// The observer captures immutable policy and synchronized work counters.
	// Both proxy legs drain before the request goroutine touches gin.Context.
	meter := newDeepSeekWSConservativeMeter(c)
	hostedTools := newResponseWSHostedTools(c, meta)
	turns := newResponseWSTurns(c, meta, preConsumedQuota)
	stored := newResponseWSStore(c, meta)
	var frameFunded atomic.Int64
	admission := responseWebSocketToolAdmission(c, meta, &frameFunded, turns)
	bizErrResult, usage, _ := openai.ResponseAPIWebSocketHandlerWithAdmission(
		c, meta, func(ctx context.Context, frame []byte, upstreamURL string) error {
			if err := admission(ctx, frame, upstreamURL); err != nil {
				return err
			}
			// The frame still names the response it continues by the id the caller knows.
			stored.admit(frame)
			return nil
		}, openai.ResponseAPIWebSocketObservers{
			OnForwardedCreate: meter.onForwardedCreate,
			OnUpstreamEvent: func(frame []byte) {
				meter.onUpstreamEvent(frame)
				hostedTools.observe(frame)
				turns.observe(frame)
			},
			// The provider can answer before OnForwardedCreate runs, so the turn and
			// its tools are recorded before the frame is sent.
			PrepareCreate: func(frame []byte) ([]byte, string, error) {
				outbound, tier, err := turns.prepare(frame)
				if err == nil {
					hostedTools.declare(outbound)
				}
				return outbound, tier, err
			},
			OnTurnOutcome: func(outcome openai.ResponseAPIWSTurnOutcome) {
				turns.settle(outcome)
				stored.answered(outcome)
			},
			OnStoredResponse: stored.keep,
			Drain: openai.ResponseAPIWebSocketDrain{Limit: responseWSDrainLimit, Stop: responseWSDrainStop,
				Grace: responseWSDrainGrace()},
		},
	)
	// Both proxy goroutines have drained; the holds of all frames settle with the
	// handshake's.
	preConsumedQuota = helper.SaturatingAdd(preConsumedQuota, frameFunded.Load())
	markPreConsumed(c, preConsumedQuota)
	if bizErrResult != nil {
		scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "ws_proxy_failed")
		return true, bizErrResult
	}

	stored.finish()

	if usage == nil {
		usage = &relaymodel.Usage{}
	}
	if turns.unused() {
		// The caller sent no create, or the provider answered every one with an error
		// before starting a response. Nothing was used, as for a refused HTTP request.
		scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "ws_without_provider_work")
		return true, nil
	}
	meter.settle(c, meta, &usage)
	hostedTools.settle(c, usage)
	turns.finish(usage)
	for _, receipt := range usage.SettlementReceipts {
		if receipt.Answering != nil {
			warnUnpricedServedModels(c, meta, receipt.Answering.Served)
		}
	}

	lg.Debug("response api websocket completed with usage",
		zap.Int("prompt_tokens", usage.PromptTokens),
		zap.Int("completion_tokens", usage.CompletionTokens),
		zap.Int("total_tokens", usage.TotalTokens),
		zap.String("model", meta.ActualModelName),
	)

	// OpenAI's WebSocket does not reliably state usage. Settling at zero would refund
	// the reservation and make the work free, so the reservation is published as the
	// final, estimated charge instead. An explicitly incomplete receipt settles below.
	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 && usage.ToolsCost == 0 && usage.BillingEstimateReason == "" && len(usage.SettlementReceipts) == 0 {
		lg.Warn("response api websocket returned zero usage, keeping pre-consumed quota as-is",
			zap.Int64("pre_consumed_quota", preConsumedQuota),
			zap.String("model", meta.ActualModelName),
			zap.String("request_id", c.GetString(ctxkey.RequestId)),
		)
		markBillingReconciled(c)
		markRetainedReservationPending(c, "ws_usage_missing")
		return true, nil
	}

	settleAttempt(c, meta, meta.ActualModelName, usage, nil, prices.tokenEstimate(usage), func(ctx context.Context) int64 {
		return postConsumeResponseAPIQuota(withSettlementFloor(ctx, usage), usage, meta, meta.ActualModelName, preConsumedQuota, prices)
	})
	return true, nil
}

// responseWebSocketHandshakeTierRequest returns the request that the handshake's hold
// prices. No create frame has arrived yet, so for a model with context tiers it assumes
// the published output ceiling; the quote of each frame decides what the frame needs.
// Parameters: meta is the attempt and prices its tariff.
func responseWebSocketHandshakeTierRequest(meta *metalib.Meta, prices attemptPrices) *openai.ResponseAPIRequest {
	request := &openai.ResponseAPIRequest{Model: meta.ActualModelName}
	if prices.groupRatio == 0 {
		return request
	}
	provider := resolvePricingAdaptor(meta)
	cfg, known := pricing.ResolveModelConfigRatioOnly(meta.ActualModelName, prices.configs, provider, meta.StartTime)
	if !known || len(cfg.Tiers) == 0 {
		return request
	}
	effective, _ := pricing.ResolveModelConfig(meta.ActualModelName, prices.configs, provider, meta.StartTime)
	output := int(effective.MaxOutputTokens)
	if output <= 0 {
		output = int(effective.MaxTokens)
	}
	if output <= 0 {
		upstream, _ := pricing.ResolveModelMetadata(meta.ActualModelName, provider, meta.StartTime)
		output = int(upstream.MaxOutputTokens)
	}
	if output > 0 {
		request.MaxOutputTokens = &output
	}
	return request
}
