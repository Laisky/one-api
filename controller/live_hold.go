package controller

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/meta"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

// liveHold is the durable, leased quota reservation of one voice session: a GPT-Live
// session or a Realtime call. It extends the reservation, renews the lease with every
// checkpoint, notices when another instance took the session over and commits the
// settlement exactly once. What the session costs is decided by the accounting that
// embeds it. It never retains a gin context.
type liveHold struct {
	ctx     context.Context
	lg      glog.Logger
	api     voiceAPI
	id      string
	owner   string
	meta    *meta.Meta
	timings liveEngineTimings
	started time.Time

	mu         sync.Mutex
	record     model.LiveSession
	reserved   int64
	topUps     int
	unfunded   int64
	activated  bool
	finishing  bool
	leaseUntil time.Time

	stopOnce   sync.Once
	stopping   chan struct{}
	stopReason atomic.Pointer[openai.LiveStop]
	lostOnce   sync.Once
	// owned is cancelled, and lost thereby closed, when another instance has taken the
	// session over. Work on the provider's session that must then end at once uses it.
	owned    context.Context
	disown   context.CancelFunc
	lost     <-chan struct{}
	beatStop chan struct{}
	beatDone chan struct{}
}

// initHold prepares the hold of a recorded session. Parameters: ctx is detached and
// carries the logger, lg logs, api is the provider API, relayMeta the route and record the
// row, whose LeaseOwner owns the hold. Returns: none.
func (e *liveHold) initHold(ctx context.Context, lg glog.Logger, api voiceAPI, relayMeta *meta.Meta, record model.LiveSession) {
	e.ctx, e.lg, e.api, e.meta = ctx, lg, api, relayMeta
	e.id, e.owner, e.record, e.reserved = record.ID, record.LeaseOwner, record, record.ReservedQuota
	e.timings, e.started = currentLiveTimings(), time.UnixMilli(record.StartedAtMs).UTC()
	e.leaseUntil = time.UnixMilli(record.LeaseUntilMs)
	e.stopping = make(chan struct{})
	e.owned, e.disown = context.WithCancel(ctx)
	e.lost = e.owned.Done()
}

// open reserves the first quota of the session and records it durably with a provisional
// consume log, before anything reaches the provider. Parameters: c is the request, quota
// the reservation and state the exported evidence of the new session. Returns: nothing
// was kept when an error is returned; errkind.InsufficientQuota means that the payer
// cannot fund the session.
func (e *liveHold) open(c *gin.Context, quota int64, state []byte) error {
	e.record.InitialQuota, e.record.LedgerState = quota, string(state)
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
	defer cancel()
	if err := model.ReserveLiveSession(ctx, &e.record); err != nil {
		if errkind.Of(err) != errkind.InsufficientQuota {
			// The reservation may have been stored although its confirmation was lost.
			e.planRefund(e.refundDetail("live_session_not_recorded"))
		}
		return errors.Wrap(err, "reserve live session quota")
	}
	e.reserved = e.record.ReservedQuota
	// A free session holds nothing but still appears in the usage log.
	logID := rtRecordProvisionalLog(c, e.meta, e.meta.ActualModelName, max(e.reserved, 1))
	if logID > 0 {
		if err := model.AttachLiveSessionLog(ctx, e.id, e.owner, logID); err != nil {
			e.refund("live_session_not_recorded")
			if logErr := model.ReconcileConsumeLog(ctx, logID, 0, "refunded: live_session_not_recorded", 0, 0, 0, nil); logErr != nil {
				e.lg.Warn("live session provisional log was not closed", zap.Int("provisional_log_id", logID), zap.String("error", logErr.Error()))
			}
			return errors.Wrap(err, "record live session log")
		}
		e.record.ProvisionalLogID = logID
	}
	e.lg.Debug("live session reserved", zap.String("live_session_id", e.id), zap.String("surface", e.record.Surface),
		zap.String("transport", e.record.Transport), zap.Int64("reserved_quota", e.reserved))
	return nil
}

// refund closes a session that never reached the provider and returns its hold. A
// refund that cannot be written now is completed by recovery. Parameters: reason names
// the failure in the consume log. Returns: none.
func (e *liveHold) refund(reason string) { e.refundAs(e.refundDetail(reason)) }

// refundDetail describes a refund. Parameters: reason names the failure. Returns: the
// consume-log projection.
func (e *liveHold) refundDetail(reason string) model.ConsumeLogReconcileDetail {
	return model.ConsumeLogReconcileDetail{Content: "refunded: " + reason,
		Metadata: model.LogMetadata{"live_session_id": e.id, "live_transport": e.record.Transport}}
}

// refundAs is refund with a prepared description. Parameters: detail is the consume-log
// projection. Returns: none.
func (e *liveHold) refundAs(detail model.ConsumeLogReconcileDetail) {
	e.haltHeartbeat()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finishing = true
	e.commitLocked(model.LiveSessionFailed, 0, nil, detail)
}

// planRefund records that a session never existed at the provider, so that recovery
// refunds it instead of charging what a session of unknown outcome costs. Parameters:
// detail is the consume-log projection of the refund. Returns: whether it is recorded; a
// row that does not exist needs no refund.
func (e *liveHold) planRefund(detail model.ConsumeLogReconcileDetail) bool {
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
	defer cancel()
	err := model.PlanLiveSessionRefund(ctx, e.id, e.owner, detail)
	if err != nil && !errors.Is(err, model.ErrLiveSessionLeaseLost) {
		e.lg.Warn("live session refund could not be recorded", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
	}
	return err == nil
}

// newLiveRecord describes the session of a routed request. Parameters: c is the request,
// transport the durable transport name, relayMeta the route, group the group multiplier
// and channel the row whose prices the session keeps, or nil. Returns: a record that is
// leased by a new owner, or an error when the prices cannot be recorded.
func newLiveRecord(c *gin.Context, transport string, relayMeta *meta.Meta, group float64, channel *model.Channel) (model.LiveSession, error) {
	prices := ""
	if channel != nil {
		var err error
		if prices, err = model.LivePricingSnapshot(channel); err != nil {
			return model.LiveSession{}, errors.Wrap(err, "record live session prices")
		}
	}
	now, lease := time.Now().UTC(), currentLiveTimings().Lease
	if transport != model.LiveTransportWebSocket {
		// Nothing renews the lease while the provider starts the session, and no other
		// instance may adopt it before the outcome is known.
		lease += liveCreateTimeout
	}
	return model.LiveSession{ID: model.NewLiveSessionID(), Transport: transport,
		UserID: relayMeta.UserId, UserUUID: relayMeta.UserUUID, Username: c.GetString(ctxkey.Username),
		TokenID: relayMeta.TokenId, TokenUUID: relayMeta.TokenUUID, TokenName: relayMeta.TokenName,
		ChannelID: relayMeta.ChannelId, ChannelUUID: relayMeta.ChannelUUID, ChannelType: relayMeta.ChannelType,
		Model: relayMeta.ActualModelName, OriginModel: relayMeta.OriginModelName, GroupRatio: group,
		RequestID: c.GetString(ctxkey.RequestId), TraceID: tracing.GetTraceID(c), StartedAtMs: now.UnixMilli(),
		ChannelPricing: prices, LeaseOwner: newLiveOwner(), LeaseUntilMs: now.Add(lease).UnixMilli()}, nil
}

// Stop ends the session once. Parameters: reason is the gateway's reason, or nil
// when the caller ended it. Returns: none.
func (e *liveHold) Stop(reason *openai.LiveStop) {
	e.stopOnce.Do(func() {
		if reason != nil {
			e.stopReason.Store(reason)
			e.lg.Info("live session stopped by the gateway", zap.String("live_session_id", e.id), zap.String("code", reason.Code))
		}
		close(e.stopping)
	})
}

// Stopping returns the channel closed by the first Stop. It takes no parameters.
func (e *liveHold) Stopping() <-chan struct{} { return e.stopping }

// StopReason returns the gateway's reason for stopping, or nil. It takes no
// parameters.
func (e *liveHold) StopReason() *openai.LiveStop { return e.stopReason.Load() }

// isStopping reports whether Stop was called. It takes no parameters.
func (e *liveHold) isStopping() bool {
	select {
	case <-e.stopping:
		return true
	default:
		return false
	}
}

// markLost records that another owner holds the session. This owner then stops
// without writing or settling anything. It takes no parameters.
func (e *liveHold) markLost() {
	e.lostOnce.Do(func() {
		e.lg.Warn("live session is owned by another instance", zap.String("live_session_id", e.id))
		e.disown()
	})
	e.Stop(&openai.LiveStop{Code: "session_ownership_lost", Message: "the " + e.api.noun + " is managed by another gateway instance"})
}

// isLost reports whether another owner holds the session. It takes no parameters.
func (e *liveHold) isLost() bool {
	select {
	case <-e.lost:
		return true
	default:
		return false
	}
}

// activateAs durably links the provider session. Parameters: providerID is a valid
// provider session ID and video whether the answer accepted video; the caller
// holds e.mu or is the only user. Returns: a wrapped write error.
func (e *liveHold) activateAs(providerID string, video bool) error {
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
	defer cancel()
	leaseUntil := time.Now().UTC().Add(e.timings.Lease)
	if err := model.ActivateLiveSession(ctx, e.id, e.owner, providerID, video, leaseUntil.UnixMilli()); err != nil {
		if errors.Is(err, model.ErrLiveSessionLeaseLost) {
			e.markLost()
		}
		return errors.Wrap(err, "activate live session")
	}
	e.activated, e.leaseUntil = true, leaseUntil
	e.record.ProviderSessionID, e.record.Video, e.record.State = providerID, video, model.LiveSessionActive
	return nil
}

// activateRetrying is activateAs with a few attempts, because a session that no row
// names could not be followed after a crash. Parameters and returns: as activateAs.
func (e *liveHold) activateRetrying(providerID string, video bool) error {
	return e.timings.retry(e.ctx, func(context.Context) error { return e.activateAs(providerID, video) })
}

// startBeats begins periodic work. Parameters: beat runs at every heartbeat with its
// time. Returns: none; haltHeartbeat must follow.
func (e *liveHold) startBeats(beat func(time.Time)) {
	e.beatStop, e.beatDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(e.beatDone)
		ticker := time.NewTicker(e.timings.Heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-e.beatStop:
				return
			case <-e.lost:
				return
			case now := <-ticker.C:
				beat(now)
			}
		}
	}()
}

// haltHeartbeat stops the heartbeat and waits for its last write. It takes no
// parameters.
func (e *liveHold) haltHeartbeat() {
	if e.beatStop != nil {
		close(e.beatStop)
		<-e.beatDone
		e.beatStop = nil
	}
}

// coverLocked raises the reservation to need. Parameters: need is the quota that must be
// reserved, increment returns the preferred top-up, which limits database writes, and
// owed the cost of the session so far; the caller holds e.mu. Returns: none; a session
// that cannot be funded is stopped.
func (e *liveHold) coverLocked(need int64, increment, owed func() int64) {
	if need <= e.reserved {
		return
	}
	shortfall := need - e.reserved
	amount, err := e.extend(max(shortfall, increment()), shortfall)
	switch {
	case err == nil:
		e.reserved += amount
		e.topUps++
		e.lg.Debug("live session budget extended", zap.String("live_session_id", e.id),
			zap.Int64("increment_quota", amount), zap.Int64("reserved_quota", e.reserved))
	case errors.Is(err, model.ErrLiveSessionLeaseLost):
		e.markLost()
	case errkind.Of(err) == errkind.InsufficientQuota:
		e.unfunded = shortfall
		// Insufficient quota is a client condition: WARN without a stack.
		e.lg.Warn("live session budget exhausted", zap.String("live_session_id", e.id), zap.String("error", err.Error()),
			zap.Int64("reserved_quota", e.reserved), zap.Int64("required_quota", need))
		e.Stop(&openai.LiveStop{Code: "insufficient_quota", Message: "insufficient quota to continue the " + e.api.noun})
	default:
		// A transient failure is tolerated while the reservation still covers what the
		// session has already cost.
		e.lg.Warn("live session budget extension failed", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
		if owed() > e.reserved {
			e.unfunded = shortfall
			e.Stop(&openai.LiveStop{Code: "billing_unavailable", Message: "the gateway cannot reserve quota for the " + e.api.noun})
		}
	}
}

// extend debits a reservation increment together with the session row. Parameters:
// preferred is the increment that limits database writes and shortfall the least
// amount that is enough. Returns: the debited amount or the write error.
func (e *liveHold) extend(preferred, shortfall int64) (int64, error) {
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
	defer cancel()
	err := model.ExtendLiveSessionReservation(ctx, e.id, e.owner, e.record.TokenID, e.record.UserID, preferred)
	if err != nil && preferred > shortfall && errkind.Of(err) == errkind.InsufficientQuota {
		preferred = shortfall
		err = model.ExtendLiveSessionReservation(ctx, e.id, e.owner, e.record.TokenID, e.record.UserID, preferred)
	}
	if err != nil {
		return 0, errors.Wrap(err, "extend live session reservation")
	}
	return preferred, nil
}

// persistLocked stores the evidence of the session and renews the lease. Parameters:
// state is the exported evidence, committed what the session would cost now and expiresAt
// the provider's expiry in Unix seconds, zero when unknown; the caller holds e.mu.
// Returns: none; a failed write is retried by the next heartbeat.
func (e *liveHold) persistLocked(state []byte, committed, expiresAt int64) {
	leaseUntil := time.Now().UTC().Add(e.timings.Lease)
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
	defer cancel()
	err := model.CheckpointLiveSession(ctx, e.id, e.owner, model.LiveSessionCheckpoint{CommittedQuota: committed,
		LedgerState: string(state), LeaseUntilMs: leaseUntil.UnixMilli(), ExpiresAtMs: max(expiresAt, 0) * 1000, Vouched: !e.finishing})
	switch {
	case err == nil:
		e.leaseUntil = leaseUntil
	case errors.Is(err, model.ErrLiveSessionLeaseLost):
		e.markLost()
	default:
		e.lg.Warn("live session checkpoint failed", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
	}
}

// releaseLocked ends the lease, so that another instance adopts the running session at
// once. The caller holds e.mu.
func (e *liveHold) releaseLocked() {
	if e.isLost() {
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
	defer cancel()
	if err := model.ReleaseLiveSessionLease(ctx, e.id, e.owner); err != nil {
		// The lease then expires by itself.
		e.lg.Warn("live session lease release failed", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
		return
	}
	e.lg.Info("live session released for adoption", zap.String("live_session_id", e.id))
}

// commitLocked writes the terminal state and the money in one transaction, retrying
// transient failures. A refund that fails is recorded for recovery, which would otherwise
// not know that nothing ran. Parameters: state, total and detail are the settlement and evidence
// the final exported evidence, which is dropped when it is too large; the caller holds
// e.mu. Returns: whether it is durable.
func (e *liveHold) commitLocked(state string, total int64, evidence []byte, detail model.ConsumeLogReconcileDetail) bool {
	exported := ""
	if len(evidence) <= model.MaxLiveSessionLedgerState {
		exported = string(evidence)
	}
	began, delay := time.Now(), e.timings.SettleRetry
	record := func(ok bool) {
		metrics.Recorder().RecordBillingOperation(began, "live_session_settle", ok, e.record.UserID, e.record.ChannelID, e.record.Model, float64(total))
	}
	for attempt, planned := 1, false; ; attempt++ {
		ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
		err := model.SettleLiveSession(ctx, e.id, e.owner, state, total, exported, detail)
		cancel()
		if err == nil {
			break
		}
		if errors.Is(err, model.ErrLiveSessionLeaseLost) {
			e.markLost()
			return false
		}
		planned = planned || (state == model.LiveSessionFailed && e.planRefund(detail))
		if attempt == liveSettleAttempts {
			e.lg.Error("live session settlement is deferred to recovery", zap.String("live_session_id", e.id), zap.Int64("quota", total), zap.Error(err))
			record(false)
			return false
		}
		e.lg.Warn("live session settlement will be retried", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
		time.Sleep(delay)
		delay *= 2
	}
	record(true)
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
	defer cancel()
	if err := model.FlushLiveSessionLogs(ctx); err != nil {
		// The row keeps the log projection until a recovery pass delivers it.
		e.lg.Warn("live session consume log delivery will be retried", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
	}
	return true
}

// settlementLog completes the consume-log projection of a settlement. Parameters: metadata
// is the evidence of the price and may be nil, result the price, content the description,
// end the end of the session, total the charge and carried the part of it that stands for
// unreadable evidence; the caller holds e.mu. Returns: the projection.
func (e *liveHold) settlementLog(metadata model.LogMetadata, result quotautil.ComputeResult, content string, end time.Time, total, carried int64) model.ConsumeLogReconcileDetail {
	if metadata == nil {
		metadata = model.LogMetadata{}
	}
	metadata["live_session_id"], metadata["live_transport"] = e.id, e.record.Transport
	metadata["realtime_budget_reserved"], metadata["realtime_budget_top_ups"] = e.reserved, e.topUps
	if e.unfunded > 0 {
		metadata["realtime_budget_exhausted"], metadata["realtime_budget_unfunded_estimate"] = true, e.unfunded
	}
	if reason := e.StopReason(); reason != nil {
		metadata["live_stop_reason"] = reason.Code
	}
	if carried > 0 {
		metadata["live_unreadable_evidence_quota"] = carried
	}
	metadata[model.LogMetadataKeyUserAPIFormat] = relaymode.String(e.api.mode)
	metadata[model.LogMetadataKeyUpstreamAPIFormat] = apitype.String(e.meta.APIType)
	return model.ConsumeLogReconcileDetail{FinalQuota: total, Content: content, PromptTokens: result.PromptTokens,
		CompletionTokens: result.CompletionTokens, CachedPromptTokens: result.CachedPromptTokens,
		ElapsedTime: max(end.Sub(e.started), 0).Milliseconds(), Metadata: metadata}
}
