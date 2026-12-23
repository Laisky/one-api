package streaming

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// ErrQuotaExceeded indicates the user's quota was exhausted during streaming.
var ErrQuotaExceeded = errors.New("streaming quota exceeded")

// QuotaTrackerParams describes the immutable configuration required to
// initialize a streaming quota tracker.
type QuotaTrackerParams struct {
	UserID                 int
	TokenID                int
	ChannelID              int
	ModelName              string
	PromptTokens           int
	ModelRatio             float64
	ChannelModelRatio      map[string]float64
	GroupRatio             float64
	PreConsumedQuota       int64
	QuotedQuota            int64
	TokenCounter           func(string, string) int
	ChannelModelConfigs    map[string]model.ModelConfigLocal
	ChannelCompletionRatio map[string]float64
	PricingAdaptor         adaptor.Adaptor
	RequestTime            time.Time
	// ServiceTier is the requested processing tier and ResidencyMultiplier the
	// channel's location surcharge; both scale the interim charges.
	ServiceTier         string
	ResidencyMultiplier float64
	// RequestAudio is the audio of the request, which costs more than text both in
	// interim charges and in a receipt that does not attribute it.
	RequestAudio relaymodel.RequestAudio
	// FlushInterval has no effect: output without funds is never delivered on credit.
	FlushInterval time.Duration
	Logger        *zap.Logger
	Ctx           context.Context
}

// QuotaTracker incrementally accounts for completion tokens during streaming
// responses and proactively deducts quota when thresholds are reached. It keeps
// track of how much quota has already been charged beyond the initial
// pre-consumption so the final reconciliation can avoid double counting.
type QuotaTracker struct {
	params        QuotaTrackerParams
	mu            sync.Mutex
	chargedQuota  int64
	completionSum int
	// speechSum is the part of completionSum that is speech, and speechBytes the
	// audio data it was estimated from.
	speechSum, speechBytes int
	// funded is a number of output tokens whose price the funds taken so far cover, and
	// lookahead the step in which it advances. Up to it, new text of a stream without a
	// receipt needs no price calculation. lookahead is zero when the model's price per
	// token depends on the length of the output.
	funded, lookahead int
	finalUsage        *relaymodel.Usage
	abortErr          error
	// reasoningSeen records that the stream showed reasoning text, which is then
	// part of completionSum.
	reasoningSeen bool
}

// firstLookahead is the output for which a new stream checks its funds at once.
const firstLookahead = 256

// NewQuotaTracker constructs a streaming quota tracker. Parameters: params describe the
// request and its prices; the logger and the context are optional.
func NewQuotaTracker(params QuotaTrackerParams) *QuotaTracker {
	if params.Ctx == nil {
		params.Ctx = context.Background()
	}
	if params.Logger == nil {
		params.Logger = zap.NewNop()
	}
	tracker := &QuotaTracker{params: params, lookahead: firstLookahead}
	name := pricing.TariffModelName(params.ModelName, params.ChannelModelConfigs, params.PricingAdaptor)
	config, _ := pricing.ResolveModelConfigRatioOnly(name, params.ChannelModelConfigs, params.PricingAdaptor, params.RequestTime)
	if slices.ContainsFunc(config.Tiers, func(tier adaptor.ModelRatioTier) bool { return tier.OutputTokenThreshold > 0 }) {
		tracker.lookahead = 0
	}
	return tracker
}

// userRef resolves the identity of the user this tracker bills. The tracker's
// logger is not necessarily request-bound (it defaults to a no-op logger), so
// log sites must carry the identity explicitly.
//
// Return values:
//   - identity.UserRef: the request identity's user when available, otherwise a
//     ref carrying only the configured user id.
func (t *QuotaTracker) userRef() identity.UserRef {
	ref := identity.FromContext(t.params.Ctx).User
	if ref.ID == 0 {
		ref.ID = t.params.UserID
	}
	return ref
}

// StoreTracker attaches the tracker to the gin context for downstream access.
func StoreTracker(c *gin.Context, tracker *QuotaTracker) {
	if c == nil {
		return
	}
	c.Set(ctxkey.StreamingQuotaTracker, tracker)
}

// FromContext retrieves the tracker from the gin context, if present.
func FromContext(c *gin.Context) *QuotaTracker {
	if c == nil {
		return nil
	}
	if v, ok := c.Get(ctxkey.StreamingQuotaTracker); ok {
		if tracker, ok := v.(*QuotaTracker); ok {
			return tracker
		}
	}
	return nil
}

// RecordCompletionTokens registers newly generated completion tokens and
// atomically funds every additional unreserved observation. The delta should
// represent text tokens only; prompt tokens are handled via pre-consumption.
func (t *QuotaTracker) RecordCompletionTokens(delta int) error {
	return t.recordOutput(delta, 0)
}

// recordOutput is RecordCompletionTokens for output with speech. Parameters: text
// counts new text tokens and speech the bytes of new audio data. Returns: a funding
// error.
func (t *QuotaTracker) recordOutput(text, speech int) error {
	if text <= 0 && speech <= 0 {
		return t.CheckAffordability()
	}

	t.mu.Lock()
	if speech > 0 {
		t.funded, t.lookahead = 0, 0 // speech and text have different prices
	}
	t.speechBytes += max(speech, 0)
	tokens := speechTokens(t.speechBytes)
	delta := max(text, 0) + max(tokens-t.speechSum, 0)
	t.speechSum = max(t.speechSum, tokens)
	t.completionSum += delta
	// New output after a cumulative receipt is not covered by that receipt.
	// Preserve its input/cache dimensions but mark the growing output estimated.
	if t.finalUsage != nil {
		if t.finalUsage.CompletionTokens == 0 || t.finalUsage.OutputEstimate != relaymodel.OutputReported {
			t.finalUsage.OutputEstimate = t.outputEstimateLocked()
		}
		t.finalUsage.CompletionTokens = t.completionSum
		t.finalUsage.CompletionTokensDetails = t.outputDetailsLocked(t.finalUsage.CompletionTokensDetails)
		t.finalUsage.TotalTokens = t.finalUsage.PromptTokens + t.completionSum
		t.finalUsage.BillingEstimateReason = "stream_output_after_last_receipt"
	}
	err := t.flushLocked()
	t.mu.Unlock()
	if err != nil {
		return errors.Wrap(err, "flush streaming quota during record")
	}
	return nil
}

// UpdateFinalUsage stores the usage reported by the upstream provider. This is
// used during final reconciliation to prefer authoritative token counts.
func (t *QuotaTracker) UpdateFinalUsage(usage *relaymodel.Usage) {
	if usage == nil {
		return
	}
	t.mu.Lock()
	clone := *usage
	if usage.PromptTokensDetails != nil {
		details := *usage.PromptTokensDetails
		clone.PromptTokensDetails = &details
	}
	if usage.CompletionTokensDetails != nil {
		details := *usage.CompletionTokensDetails
		clone.CompletionTokensDetails = &details
	}
	clone.PromptTokens = max(clone.PromptTokens, 0)
	clone.CompletionTokens = max(clone.CompletionTokens, 0)
	if clone.BillingEstimateReason != "" {
		clone.PromptTokens = max(clone.PromptTokens, t.params.PromptTokens)
		if clone.CompletionTokens < t.completionSum {
			clone.CompletionTokens = t.completionSum
			clone.OutputEstimate = t.outputEstimateLocked()
		}
		if clone.OutputEstimate == relaymodel.OutputWithoutReasoning {
			clone.OutputEstimate = t.outputEstimateLocked()
		}
		if remainder := clone.TotalTokens - clone.PromptTokens; clone.PromptCache != relaymodel.PromptCacheExcluded && remainder > clone.CompletionTokens {
			clone.CompletionTokens, clone.OutputEstimate = remainder, relaymodel.OutputReported
		}
		clone.TotalTokens = max(clone.TotalTokens, clone.PromptTokens+clone.CompletionTokens)
		clone.BillingEstimateQuotaFloor = max(clone.BillingEstimateQuotaFloor, t.params.QuotedQuota)
	}
	if clone.BillingEstimateReason != "" {
		clone.CompletionTokensDetails = t.outputDetailsLocked(clone.CompletionTokensDetails)
	} else if clone.CompletionTokensDetails != nil {
		t.speechSum = clone.CompletionTokensDetails.AudioTokens
	}
	t.finalUsage = &clone
	t.params.PromptTokens = clone.PromptTokens
	t.completionSum = clone.CompletionTokens
	t.mu.Unlock()
}

// Finalize flushes any remaining quota and returns the usage snapshot alongside
// the amount already charged during streaming.
func (t *QuotaTracker) Finalize(finalUsage *relaymodel.Usage) (*relaymodel.Usage, int64, error) {
	if finalUsage != nil {
		t.UpdateFinalUsage(finalUsage)
	}

	t.mu.Lock()
	err := t.flushLocked()
	snapshot := t.currentUsageLocked()
	charged := t.chargedQuota
	abortErr := t.abortErr
	t.mu.Unlock()

	if abortErr != nil {
		return snapshot, charged, abortErr
	}
	if err != nil {
		return snapshot, charged, errors.Wrap(err, "flush streaming quota during finalize")
	}
	return snapshot, charged, nil
}

// ChargedQuota returns the total quota charged during streaming (excluding the
// initial pre-consumption amount).
func (t *QuotaTracker) ChargedQuota() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.chargedQuota
}

// AbortError reports any terminal error encountered by the tracker (for
// example, insufficient quota).
func (t *QuotaTracker) AbortError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.abortErr
}

// CheckAffordability atomically funds the usage observed so far.
func (t *QuotaTracker) CheckAffordability() error {
	t.mu.Lock()
	err := t.flushLocked()
	t.mu.Unlock()
	if err != nil {
		return errors.Wrap(err, "flush streaming quota")
	}
	return nil
}

// flushLocked takes the funds for output that the reservation and earlier debits do not
// cover. Reserved work causes no debit; every excess must atomically acquire owner and token
// funds. The caller holds the mutex.
func (t *QuotaTracker) flushLocked() error {
	if t.abortErr != nil {
		return t.abortErr
	}
	if t.finalUsage == nil && t.completionSum <= t.funded {
		return nil
	}
	delta := t.computeTargetQuotaLocked() - t.chargedQuota
	if delta <= 0 {
		t.lookAheadLocked()
		return nil
	}

	if err := t.ensureQuotaLocked(delta); err != nil {
		wrappedErr := errors.Wrap(err, "ensure quota during streaming flush")
		if errors.Is(err, ErrQuotaExceeded) {
			t.abortErr = wrappedErr
		}
		return wrappedErr
	}

	ctx := t.params.Ctx
	if err := model.PostConsumeTokenQuota(ctx, t.params.TokenID, delta); err != nil {
		err = errors.Wrap(err, "post consume token quota during streaming flush")
		t.abortErr = err
		return err
	}

	if err := model.CacheDecreaseUserQuota(ctx, t.params.UserID, delta); err != nil {
		t.params.Logger.Warn("streaming quota tracker failed to update user cache",
			append(t.userRef().Zap(), zap.Error(err))...)
	}

	t.chargedQuota += delta
	return nil
}

// lookAheadLocked advances funded by lookahead tokens if the funds cover their price too, so
// that most chunks of a stream need no calculation. Near the end of the funds the steps
// shrink to nothing. The caller holds the mutex.
func (t *QuotaTracker) lookAheadLocked() {
	if t.finalUsage != nil || t.lookahead == 0 {
		return
	}
	observed := t.completionSum
	t.completionSum += t.lookahead
	if t.computeTargetQuotaLocked() <= t.chargedQuota {
		t.funded, t.lookahead = t.completionSum, 2*t.lookahead
	} else {
		t.lookahead /= 2
	}
	t.completionSum = observed
}

// computeTargetQuotaLocked returns the price of the observed usage beyond the initial
// reservation. The caller holds the mutex.
func (t *QuotaTracker) computeTargetQuotaLocked() int64 {
	usage := t.currentUsageLocked()
	result := quotautil.Compute(quotautil.ComputeInput{
		Usage:                  usage,
		ModelName:              t.params.ModelName,
		ModelRatio:             t.params.ModelRatio,
		ChannelModelRatio:      t.params.ChannelModelRatio,
		GroupRatio:             t.params.GroupRatio,
		ChannelModelConfigs:    t.params.ChannelModelConfigs,
		ChannelCompletionRatio: t.params.ChannelCompletionRatio,
		PricingAdaptor:         t.params.PricingAdaptor,
		RequestTime:            t.params.RequestTime,
		ServiceTier:            t.params.ServiceTier,
		ResidencyMultiplier:    t.params.ResidencyMultiplier,
		RequestAudio:           t.params.RequestAudio,
	})
	return max(result.TotalQuota-t.params.PreConsumedQuota, 0)
}

// ensureQuotaLocked reports ErrQuotaExceeded when the user cannot pay delta more quota.
func (t *QuotaTracker) ensureQuotaLocked(delta int64) error {
	remaining, err := model.CacheGetUserQuota(t.params.Ctx, t.params.UserID)
	if err != nil {
		return errors.Wrap(err, "get user quota during streaming flush")
	}
	if remaining < delta {
		return errors.WithStack(ErrQuotaExceeded)
	}
	return nil
}

// currentUsageLocked returns the last receipt, or an estimate from the observed output. The
// caller holds the mutex and owns the result.
func (t *QuotaTracker) currentUsageLocked() *relaymodel.Usage {
	if t.finalUsage != nil {
		// Return a defensive copy to avoid accidental mutation downstream.
		clone := *t.finalUsage
		if clone.BillingEstimateReason != "" {
			clone.BillingEstimateQuotaFloor = max(clone.BillingEstimateQuotaFloor, t.params.QuotedQuota)
		}
		return &clone
	}
	total := t.params.PromptTokens + t.completionSum
	usage := &relaymodel.Usage{
		BillingEstimateReason:     "stream_usage_not_reported",
		OutputEstimate:            t.outputEstimateLocked(),
		BillingEstimateQuotaFloor: t.params.QuotedQuota,
		PromptTokens:              t.params.PromptTokens,
		CompletionTokens:          t.completionSum,
		TotalTokens:               total,
		CompletionTokensDetails:   t.outputDetailsLocked(nil),
	}
	if recording := t.params.RequestAudio.InputTokens; recording > 0 {
		usage.PromptTokensDetails = &relaymodel.UsagePromptTokensDetails{AudioTokens: min(recording, usage.PromptTokens)}
	}
	return usage
}

// outputDetailsLocked attributes the observed output to speech and text, so that
// an unfinished stream pays the audio price for the speech it delivered and for
// nothing else. Parameter details is the last receipt's breakdown, which may be nil
// and is not modified. Returns: the breakdown, or details for a request without
// audio.
func (t *QuotaTracker) outputDetailsLocked(details *relaymodel.UsageCompletionTokensDetails) *relaymodel.UsageCompletionTokensDetails {
	if t.speechSum == 0 && !t.params.RequestAudio.Output {
		return details
	}
	var owned relaymodel.UsageCompletionTokensDetails
	if details != nil {
		owned = *details
	}
	owned.AudioTokens = max(owned.AudioTokens, t.speechSum)
	owned.TextTokens = max(t.completionSum-owned.AudioTokens-owned.ReasoningTokens, owned.TextTokens)
	return &owned
}

// outputEstimateLocked classifies the locally counted output of the stream. The
// caller holds the mutex. Returns: whether reasoning text is part of the count.
func (t *QuotaTracker) outputEstimateLocked() relaymodel.OutputEstimate {
	return relaymodel.LocalOutputEstimate(t.reasoningSeen)
}
