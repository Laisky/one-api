package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	applog "github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/common/relayctx"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/middleware"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/monitor"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/asyncvideo"
	rcontroller "github.com/Laisky/one-api/relay/controller"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// relayRun carries one client request through its attempts on the channels of its pool.
type relayRun struct {
	c *gin.Context
	// ctx is detached from the request. Like lg, it names the channel of the latest attempt.
	ctx         context.Context
	lg          glog.Logger
	mode        int
	observation relayOutcomeObservation
	// failure is the error of the latest attempt, nil when it answered the client, and
	// dispatched the error of the latest one that was not refused by the gateway itself.
	failure, dispatched *model.ErrorWithStatusCode
	// failed describes the latest failure for the logs and the channel's health. Its group
	// and model are the routing identity from before the first attempt: some adaptors (AWS
	// Bedrock, Vertex) overwrite ctxkey.RequestModel with the channel-mapped upstream id
	// while converting the request; retry selection, ability cooldowns and success resets
	// must keep using the routed model, whose abilities exist, or the retry walk finds no
	// channel and the outcome updates no ability.
	failed processChannelRelayErrorParams
	// tried holds the channels that failed or cannot serve the request.
	tried map[int]bool
	// policy walks the untried channels strictly by descending priority until an upstream
	// 413 is seen, and then only those that may take a larger request.
	policy retrySelectionPolicy
	// capacityFloor is the largest declared max_tokens of a channel whose upstream
	// answered 413 for this request. Only an upstream 413 is capacity evidence: a
	// channel that failed otherwise, was skipped without being tried, or was
	// refused by one-api itself says nothing about whether a channel of its size
	// can serve the request.
	capacityFloor int32
}

// newRelayRun prepares the attempts for the request of c, whose first channel is selected.
func newRelayRun(c *gin.Context) *relayRun {
	return &relayRun{c: c, ctx: relayctx.Detach(c), lg: gmw.GetLogger(c), mode: relaymode.GetByPath(c.Request.URL.Path),
		observation: relayOutcomeObservation{retryOutcome: "not_needed"},
		failed: processChannelRelayErrorParams{ReadOnly: isReadOnlyRelayRequest(c), RequestID: c.GetString(helper.RequestIdKey),
			UserId: c.GetInt(ctxkey.Id), TokenId: c.GetInt(ctxkey.TokenId), Group: c.GetString(ctxkey.Group),
			OriginalModel: c.GetString(ctxkey.RequestModel), RequestURL: c.Request.URL.String()},
		tried: map[int]bool{}, policy: retrySelectStrictPriority, capacityFloor: dbmodel.NoCapacityFloor}
}

// attempt sends the request to the selected channel and records the outcome for the metrics,
// the channel's health and the next selection. It returns whether the client was answered.
func (r *relayRun) attempt() bool {
	c, relayMeta := r.c, meta.GetByContext(r.c)
	revision, channelID := relayAttemptUpstreamRevision(c), c.GetInt(ctxkey.ChannelId)
	// Derive completion from the monotonic clock: UTC() strips the monotonic
	// reading, and a wall-clock step must not make an outcome finish before it
	// started (the cooldown writer rejects such timestamps).
	clock := time.Now()
	started := clock.UTC()
	r.failure = r.observation.invoke(c, r.mode)
	completed := started.Add(time.Since(clock))
	if r.failure == nil {
		// The answer to an asynchronous task can be one about its failure.
		durable := c.GetString(asyncvideo.DurableTaskKey) != ""
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, clock, !durable || c.Writer.Status() < http.StatusBadRequest, 0, 0, 0)
		if !durable {
			recordRelayCooldownSuccess(r.ctx, c, r.mode, r.failed.Group, r.failed.OriginalModel, revision, started, completed)
			monitor.Emit(channelID, true)
		}
		return true
	}
	PrometheusMonitor.RecordRelayRequest(c, relayMeta, clock, false, 0, 0, 0)

	if !isLocalDispatchRefusal(r.failure.RawError) {
		r.dispatched = r.failure
	}
	r.tried[channelID] = true
	if isCapacityRejection(r.failure) {
		// It restricts the rest of the walk, whatever the initial failure was.
		r.capacityFloor = dbmodel.RaiseCapacityFloor(r.capacityFloor, attemptChannel(c), r.failed.OriginalModel)
		r.policy = retrySelectionPolicyFor(r.failure.StatusCode)
	}
	r.failed.StartedAt, r.failed.CompletedAt = started, completed
	r.failed.Revision, r.failed.Attempt = revision, r.observation.attempts
	r.failed.ChannelId, r.failed.ChannelName = channelID, c.GetString(ctxkey.ChannelName)
	r.failed.ActualModel, r.failed.Err = relayMeta.ActualModelName, *r.failure
	// Ensure channel error processing is completed during graceful drain
	goProcessChannelRelayError(r.ctx, r.failure, r.failed)
	return false
}

// retryVeto returns why the latest failure ends the walk, or nil when another channel may be
// tried. A transient provider error in the form of a client error does not end it.
func (r *relayRun) retryVeto() error {
	veto := shouldRetry(r.c, r.failure)
	transient, reason := classifyRetryableUpstreamClientError(r.failure)
	if veto == nil || !transient || videoReplayUnsafe(r.c) ||
		errors.Is(r.failure.RawError, context.Canceled) || errors.Is(r.failure.RawError, context.DeadlineExceeded) {
		return veto
	}
	r.lg.Debug("retryable upstream client error detected; keeping retry logic enabled",
		append(relayErrorMetadataLogFields(r.failure), zap.String("retry_reason", reason))...)
	return nil
}

// logVeto records why the first failure is not retried. Parameters: veto is the reason.
func (r *relayRun) logVeto(veto error) {
	preview := strings.TrimSpace(r.failure.Message)
	if r.failure.MessageContainsRawBody {
		preview = applog.Redact(preview)
	} else if len(preview) > 240 {
		preview = preview[:240] + "..."
	}
	r.lg.Debug("non-retry relay decision details",
		append(relayErrorMetadataLogFields(r.failure), zap.String("error_message_preview", preview))...)
	// retry_skip_reason already carries the decision text; zap.Error would add
	// one-api's own errors/v2 stack to a WARN line that reports a routing
	// decision, not a fault.
	r.lg.Warn("relay retry skipped after failure", appendRelayFailureFields(r.failed,
		stacklessErrorField(veto),
		zap.Bool("user_originated", isClientContextCancel(r.failure.StatusCode, r.failure.RawError) ||
			errors.Is(veto, context.Canceled) || errors.Is(veto, context.DeadlineExceeded) || isUserOriginatedRelayError(r.failure)),
		zap.String("retry_skip_reason", veto.Error()),
	)...)
}

// retryBudget returns how many attempts on other channels may follow the first failure.
func (r *relayRun) retryBudget() int {
	switch budget := max(config.RetryTimes, 0); {
	case r.failure.StatusCode == http.StatusRequestEntityTooLarge:
		// Count every untried channel of the pool, cooling ones included, rather
		// than subtracting one from the routable pool: a concurrent cooldown may
		// already have hidden the failed channel, and a cooldown ending mid-walk
		// must not lose its slot (see capacityRetryBudget).
		return capacityRetryBudget(gmw.Ctx(r.c), r.lg, r.failed.Group, r.failed.OriginalModel, r.tried)
	case isLocalDispatchRefusal(r.failure.RawError):
		// No provider attempt was made. Reserve the initial dispatch, not an
		// expanded budget of paid retries proportional to the channel count.
		return budget + 1
	case r.failure.StatusCode == http.StatusTooManyRequests && budget > 0:
		// Other channels might not be rate limited.
		r.lg.Info("429 error detected, increasing retry attempts to exhaust alternative channels", zap.Int("retry_attempts", 2*budget))
		return 2 * budget
	default:
		return budget
	}
}

// retry walks the other channels until one answers, nothing is left, or a failure forbids
// another attempt.
func (r *relayRun) retry() {
	if veto := r.retryVeto(); veto != nil {
		r.logVeto(veto)
		r.observation.retryOutcome = "policy_veto"
		return
	}
	budget := r.retryBudget()
	for left := budget; left > 0 && !videoReplayUnsafe(r.c) && rcontroller.BillingAllowsRetry(r.c) &&
		r.c.GetInt(ctxkey.SpecificChannelId) == 0 && r.c.Request.Context().Err() == nil; {
		channel := r.nextChannel(budget-left+1, left)
		if channel == nil {
			return
		}
		if !middleware.ChannelSupportsEndpointForRequest(r.c, channel, r.mode, r.failed.OriginalModel) {
			r.tried[channel.Id] = true
			continue
		}
		r.switchTo(channel, left)
		if r.attempt() {
			return
		}
		if isLocalDispatchRefusal(r.failure.RawError) {
			// Exclusions make this finite. Local incompatibility or a missing
			// channel tariff consumes neither a provider call nor its retry slot,
			// wherever it occurs in the pool.
			continue
		}
		left--
		if veto := r.retryVeto(); veto != nil {
			r.observation.retryOutcome = "policy_veto"
			r.lg.Debug("relay retry stopped after provider failure", zap.String("retry_skip_reason", veto.Error()))
			return
		}
	}
	r.observation.retryOutcome = relayObservedRetryStop(r.c)
}

// nextChannel selects the channel of the next attempt, or returns nil when none is left.
// Parameters: attempt is the number of the retry and left the budget with it, for the logs.
func (r *relayRun) nextChannel(attempt, left int) *dbmodel.Channel {
	group, name := r.failed.Group, r.failed.OriginalModel
	fields := []zap.Field{
		dbmodel.ChannelRefsField("excluded_channels", getChannelIds(r.tried)),
		zap.Int("retry_attempt", attempt),
		zap.String("retry_selection_policy", string(r.policy)),
		zap.Int32("retry_capacity_floor", r.capacityFloor),
		zap.Bool("server_transient", r.failure.StatusCode >= 500 && r.failure.StatusCode <= 599),
	}
	if config.DebugEnabled {
		r.lg.Info("Debug: Attempting retry", fields...)
	}
	channel, err := selectCapacityRetryChannel(gmw.Ctx(r.c), group, name, r.tried, r.policy, r.capacityFloor)
	if err == nil {
		return channel
	}
	fields = appendRelayFailureFields(r.failed, append(fields, zap.Int("remaining_attempts", left-1), zap.String("log_stage", "retry_decision"))...)
	if isExpectedChannelSelectionExhaustedError(err) {
		r.observation.retryOutcome = "no_alternative"
		r.lg.Warn("relay retry exhausted: no alternative channel available",
			append(fields, zap.String("selection_error", err.Error()), zap.String("retry_outcome", "no_alternative"))...)
	} else {
		r.observation.retryOutcome = "selection_failed"
		r.lg.Error("relay retry channel selection failed",
			append(fields, zap.Error(err), zap.String("retry_outcome", "selection_failed"))...)
	}
	// Log database suspension status to help distinguish between in-memory and database exclusions
	// Only check the channels that were actually excluded in this request
	logChannelSuspensionStatus(r.ctx, group, name, r.tried)
	return nil
}

// switchTo binds the request to channel for the next attempt. Parameters: left is the
// remaining budget, for the log.
func (r *relayRun) switchTo(channel *dbmodel.Channel, left int) {
	// channel is a DIFFERENT channel than the one bound onto lg, so name it
	// explicitly under its own key instead of shadowing the bound channel_id.
	r.lg.Info("using channel to retry",
		zap.String("log_stage", "retry_decision"), zap.String("retry_outcome", "selected"), zap.Int("relay_next_attempt", r.observation.attempts+1),
		zap.String("retry_channel", channel.Ref().String()),
		zap.Int64("retry_channel_priority", channel.GetPriority()),
		zap.String("retry_selection_policy", string(r.policy)),
		zap.Int32("retry_capacity_floor", r.capacityFloor),
		zap.Int("remaining_attempts", left),
	)
	// We have definitively decided to retry on a different channel. Settle the
	// just-failed attempt first: it is refunded when it provably cost nothing, and
	// otherwise charged once as a labelled estimate on its own channel. The next
	// attempt then starts with its own reservation. Terminal failures never reach
	// this point.
	rcontroller.RecordAttemptFailure(r.c, r.failure)
	rcontroller.ResetPerAttemptBillingForRetry(r.ctx, r.c)
	middleware.SetupContextForSelectedChannel(r.c, channel, r.failed.OriginalModel)
	// SetupContextForSelectedChannel re-binds the request identity onto a NEW
	// request-scoped logger, so refresh both the logger value and the detached
	// context; otherwise every later log line and the async error processor would
	// still be labelled with the first channel.
	r.lg, r.ctx = gmw.GetLogger(r.c), relayctx.Detach(r.c)
	requestBody, err := common.GetRequestBody(r.c)
	if err != nil {
		r.lg.Error("read the request body again for a retry", zap.Error(err))
	}
	r.c.Request.Body = io.NopCloser(bytes.NewReader(requestBody))
}

// answerFailure sends the final error to the client and returns whether it could.
func (r *relayRun) answerFailure() bool {
	// An exhausted local candidate (transport mismatch or missing tariff) is not
	// evidence about the request when a provider was actually tried: answer the
	// last real dispatch failure instead.
	if isLocalDispatchRefusal(r.failure.RawError) && r.dispatched != nil {
		r.failure = r.dispatched
	}
	failure := r.failure
	// Every attempted candidate was refused before any upstream contact
	// because its channel lacks a required tariff (a real dispatch failure
	// would have replaced failure above). Answer the billing-configuration
	// contract shared with image requests, not a generic dispatch failure.
	if adaptor.IsRequestPricingNotConfigured(failure.RawError) {
		failure.StatusCode = http.StatusServiceUnavailable
		failure.Error.Code = "model_pricing_not_configured"
	}
	switch {
	case failure.StatusCode < http.StatusBadRequest:
		// The provider stated its failure inside a success answer, which a client
		// would read as an empty completion.
		failure.StatusCode = http.StatusBadGateway
	case failure.StatusCode != http.StatusTooManyRequests:
	case len(r.tried) > 1:
		failure.Error.Message = fmt.Sprintf("All available channels (%d) for this model are currently rate limited, please try again later", len(r.tried)) // Message for client, not logger
	default:
		failure.Error.Message = "The current group load is saturated, please try again later"
	}
	// Client-facing decoration. The async processChannelRelayError snapshots
	// the failure synchronously at spawn time (see goProcessChannelRelayError), so
	// rewriting Message here no longer races the error-processing goroutine.
	failure.Error.Message = clientErrorMessage(&failure.Error, r.failed.RequestID)
	r.observation.errorResponseWritten = writeRelayFinalError(r.c, failure) || writeLateStreamError(r.c, r.mode, failure)
	return r.observation.errorResponseWritten
}
