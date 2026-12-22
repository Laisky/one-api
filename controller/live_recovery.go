package controller

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	liveSessionRecoveryInterval = 15 * time.Second
	liveSessionRecoveryBatch    = 16
	// liveSessionRetention keeps finished rows for audit, and longer than the 30 days
	// for which the provider lets the owner of a stored session download or fork it.
	liveSessionRetention = 32 * 24 * time.Hour
	// liveSessionRetentionEvery spaces the bounded sweeps of sessions and tickets.
	liveSessionRetentionEvery = time.Hour
)

// liveStoppingCode is the error code of sessions that a gateway shutdown ends or refuses.
const liveStoppingCode = "gateway_shutdown"

// errLiveStopping refuses a session that this process could no longer serve.
var errLiveStopping = errors.New("the gateway is shutting down")

// liveSessionLifecycle holds the background-worker context that sessions run under;
// it is cancelled at shutdown. The context is wrapped in a fixed type because
// atomic.Value rejects stores of different concrete types.
var liveSessionLifecycle atomic.Value

// liveLifecycleHolder is the fixed type stored in liveSessionLifecycle.
type liveLifecycleHolder struct{ ctx context.Context }

// SetLiveSessionLifecycleContext installs the background-worker lifecycle context.
// At shutdown WebRTC and SIP sessions are released for adoption by another instance,
// while WebSocket sessions, whose connection ends with this process, are closed and
// settled. Parameters: ctx is the worker context cancelled at shutdown. Returns: none.
func SetLiveSessionLifecycleContext(ctx context.Context) {
	if ctx != nil {
		liveSessionLifecycle.Store(liveLifecycleHolder{ctx: ctx})
	}
}

// liveSessionLifecycleContext returns the installed lifecycle context, or a
// never-cancelled one in tests and tools. Parameters: none. Returns: the context.
func liveSessionLifecycleContext() context.Context {
	if holder, ok := liveSessionLifecycle.Load().(liveLifecycleHolder); ok && holder.ctx != nil {
		return holder.ctx
	}
	return context.Background()
}

// RunLiveSessionRecovery resumes or settles GPT-Live sessions whose owning instance
// stopped renewing its lease, and delivers consume logs that settlement could not
// write. Parameters: ctx is the background-worker lifecycle context. Returns: when ctx
// is cancelled.
func RunLiveSessionRecovery(ctx context.Context) {
	ticker := time.NewTicker(liveSessionRecoveryInterval)
	defer ticker.Stop()
	var lastSweep time.Time
	for {
		recoverLiveSessions(ctx)
		if model.DB != nil && time.Since(lastSweep) >= liveSessionRetentionEvery {
			lastSweep = time.Now()
			cutoff := time.Now().UTC().Add(-liveSessionRetention).UnixMilli()
			if deleted, err := model.DeleteFinishedLiveSessions(ctx, cutoff, 1000); err != nil {
				logger.Logger.Warn("GPT-Live session retention sweep failed", zap.String("error", err.Error()))
			} else if deleted > 0 {
				logger.Logger.Debug("GPT-Live session retention sweep", zap.Int64("deleted", deleted))
			}
			sweepLiveTickets(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// recoverLiveSessions runs one recovery pass. Parameters: ctx is the lifecycle
// context. Returns: none; a session that cannot be recovered now is claimed again
// when this pass's lease expires.
func recoverLiveSessions(ctx context.Context) {
	if model.DB == nil {
		return
	}
	if model.LOG_DB != nil {
		if err := model.FlushLiveSessionLogs(ctx); err != nil && ctx.Err() == nil {
			logger.Logger.Warn("GPT-Live consume log delivery failed", zap.String("error", err.Error()))
		}
	}
	claimed, err := model.ClaimExpiredLiveSessions(ctx, newLiveOwner(), time.Now().UTC().UnixMilli(),
		currentLiveTimings().Lease.Milliseconds(), liveSessionRecoveryBatch)
	if err != nil && ctx.Err() == nil {
		// Rows claimed before the failure are still returned and owned.
		logger.Logger.Warn("GPT-Live session recovery scan failed", zap.String("error", err.Error()))
	}
	for i := range claimed {
		resume, err := adoptVoiceSession(&claimed[i])
		if err != nil {
			logger.Logger.Error("live session adoption failed; it will be retried", zap.String("live_session_id", claimed[i].ID), zap.Error(err))
			continue
		}
		model.StartBackgroundWorker(ctx, resume)
	}
}

// adoptVoiceSession rebuilds the accounting of a claimed session. Parameters: record is the
// claimed row. Returns: the work that finishes it, or an error for a transient failure.
func adoptVoiceSession(record *model.LiveSession) (func(context.Context), error) {
	if detail, planned := record.PlannedRefund(); planned {
		ctx, lg := adoptedSessionContext(record)
		hold := &liveHold{}
		hold.initHold(ctx, lg, "session", nil, *record)
		return func(context.Context) { hold.refundAs(detail) }, nil
	}
	if record.Surface == model.LiveSurfaceRealtime {
		call, err := restoreRealtimeCall(record)
		if err != nil {
			return nil, err
		}
		return call.resume, nil
	}
	session, err := restoreLiveEngine(record)
	if err != nil {
		return nil, err
	}
	return session.resume, nil
}

// resume continues an adopted session: a running one is monitored, and one that can
// no longer be observed is settled at the latest instant it can have been running.
// Parameters: lifecycle is cancelled at shutdown. Returns: when this instance has
// finished with the session.
func (e *liveEngine) resume(lifecycle context.Context) {
	e.mu.Lock()
	record, closed := e.record, e.ledger.Closed()
	e.mu.Unlock()
	vouched := time.UnixMilli(record.VouchedUntilMs).UTC()
	if record.VouchedUntilMs <= 0 {
		vouched = time.Now()
	}
	if e.activated && record.Transport == model.LiveTransportWebRTC && record.ProvisionalLogID == 0 {
		e.enrol()
	}
	switch {
	case closed:
		// Only the settlement itself was interrupted.
		e.settle(vouched)
	case record.Transport == model.LiveTransportWebSocket:
		// The connection died with the instance that served it, which had let the
		// session run no longer than this. Later owners only try to settle it.
		e.settle(vouched)
	case record.ProviderSessionID == "" && record.Transport == model.LiveTransportSIP:
		// The owner died while it placed a call, which may be running with its callee.
		e.settle(e.Expiry())
	case record.ProviderSessionID == "":
		// The owner died during creation: the caller never received an answer.
		e.settleUnjoined()
	case e.meta.APIKey == "":
		// The channel or its key was removed, so the session can neither be observed
		// nor closed: it may run until its expiry.
		e.settle(e.Expiry())
	default:
		e.monitor(lifecycle)
	}
}

// enrol gives a session that a ticket started what a creation request would have given
// it: funds for the time it runs and a consume log. It has none of them, because it was
// recorded only after it had started. A payer who cannot fund it any more has it stopped,
// and still pays for what it used. It takes no parameters.
func (e *liveEngine) enrol() {
	// Persist the unobserved time first, so that no later write can hide it.
	e.beat(time.Now())
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.isLost() {
		return
	}
	logID := model.RecordProvisionalConsumeLog(e.ctx, e.consumeLog(), max(e.reserved, 1))
	if logID <= 0 {
		return
	}
	var err error
	for attempt := range liveActivationAttempts {
		if attempt > 0 {
			time.Sleep(e.timings.SettleRetry / 4)
		}
		ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
		err = model.LinkLiveSessionLog(ctx, e.id, e.owner, logID)
		cancel()
		if err == nil {
			e.record.ProvisionalLogID = logID
			return
		}
	}
	e.lg.Warn("GPT-Live session has no consume log", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
	ctx, cancel := context.WithTimeout(e.ctx, e.timings.Write)
	defer cancel()
	if err := model.ReconcileConsumeLog(ctx, logID, 0, "refunded: live_session_not_recorded", 0, 0, 0, nil); err != nil {
		e.lg.Warn("GPT-Live provisional log was not closed", zap.Int("provisional_log_id", logID), zap.String("error", err.Error()))
	}
}

// liveSessionChannel loads the channel a session runs on. Parameters: ctx carries the
// logger and record is the session. Returns: the session's relay metadata and channel;
// a nil channel, with metadata that has no credential, when the channel no longer
// exists; or an error for a transient failure.
func liveSessionChannel(ctx context.Context, record *model.LiveSession) (*meta.Meta, *model.Channel, error) {
	mode := relaymode.Live
	if record.Surface == model.LiveSurfaceRealtime {
		mode = relaymode.Realtime
	}
	relayMeta := &meta.Meta{Mode: mode, ChannelId: record.ChannelID, ChannelUUID: record.ChannelUUID,
		ChannelType: record.ChannelType, APIType: channeltype.ToAPIType(record.ChannelType),
		UserId: record.UserID, UserUUID: record.UserUUID, TokenId: record.TokenID, TokenUUID: record.TokenUUID,
		TokenName: record.TokenName, OriginModelName: record.OriginModel, ActualModelName: record.Model,
		StartTime: time.UnixMilli(record.StartedAtMs).UTC()}
	channel, err := model.GetChannelById(record.ChannelID, true)
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && channel.UUID != record.ChannelUUID):
		return relayMeta, nil, nil
	case err != nil:
		return nil, nil, errors.Wrap(err, "load GPT-Live session channel")
	}
	relayMeta.APIKey = strings.TrimSpace(channel.Key)
	relayMeta.ModelMapping = channel.GetModelMappingWithContext(ctx)
	relayMeta.BaseURL = channel.GetBaseURL()
	if relayMeta.BaseURL == "" && channel.Type >= 0 && channel.Type < len(channeltype.ChannelBaseURLs) {
		relayMeta.BaseURL = channeltype.ChannelBaseURLs[channel.Type]
	}
	if relayMeta.Config, err = channel.LoadConfig(); err != nil {
		// Routing also keeps whatever parsed, so the session was started this way. A
		// refusal here would leave it running unmetered. The error names no value.
		gmw.GetLogger(ctx).Warn("channel config is malformed; typed config overrides are ignored",
			zap.Int("channel_id", channel.Id), zap.String("error", err.Error()))
	}
	return relayMeta, channel, nil
}

// restoreLiveLedger reads the persisted evidence of a session. Parameters: lg logs and
// record is the session. Returns: the ledger; when the evidence is unreadable, a new
// one that carries the last known cost, so it can never make the session cheaper.
func restoreLiveLedger(lg glog.Logger, record *model.LiveSession) *realtime.OpenAILiveLedger {
	ledger, err := realtime.RestoreOpenAILiveLedger([]byte(record.LedgerState))
	if err != nil {
		lg.Error("GPT-Live session evidence is unreadable; charging its last known cost on top of what follows",
			zap.Int64("committed_quota", record.CommittedQuota), zap.Error(err))
		ledger = realtime.NewOpenAILiveLedger()
		ledger.SetStarted()
		ledger.Carry(record.CommittedQuota)
	}
	if ledger.Backend().Model == "" && (err != nil || record.LedgerState == "") {
		ledger.SetBackend(realtime.OpenAILiveCall{Model: record.BackendModel, MaxOutput: record.BackendMaxOutput})
	}
	ledger.SetVideo(record.Video)
	return ledger
}

// adoptedSessionContext returns the context of a session without a request. Parameters:
// record is the session. Returns: a context that is never cancelled and its logger, both
// bound to the session's identity.
func adoptedSessionContext(record *model.LiveSession) (context.Context, glog.Logger) {
	lg := logger.Logger.With(zap.String("live_session_id", record.ID), zap.String("request_id", record.RequestID),
		zap.Int("user_id", record.UserID), zap.Int("token_id", record.TokenID), zap.Int("channel_id", record.ChannelID))
	return gmw.SetLogger(context.Background(), lg), lg
}

// restoreLiveEngine rebuilds the accounting of a claimed session. Parameters: record
// is the claimed row. Returns: the engine, or an error for a transient failure.
func restoreLiveEngine(record *model.LiveSession) (*liveEngine, error) {
	ctx, lg := adoptedSessionContext(record)
	relayMeta, channel, err := liveSessionChannel(ctx, record)
	if err != nil {
		return nil, err
	}
	if channel == nil {
		lg.Warn("GPT-Live session channel is gone; the session will be settled conservatively")
	}
	admission := existingLiveAdmission(ctx, relayMeta, channel, record)
	engine := buildLiveEngine(ctx, lg, admission, *record, restoreLiveLedger(lg, record))
	engine.activated = record.State == model.LiveSessionActive
	// Nothing was observed since the last durable write.
	engine.gapStart = time.UnixMilli(record.UpdatedAtMs).UTC()
	return engine, nil
}
