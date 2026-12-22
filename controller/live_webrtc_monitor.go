package controller

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/google/uuid"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// WebRTC session ownership parameters. A monitor renews its lease on every
// funding checkpoint; a lease that expires (the owning process stopped)
// lets any instance adopt the session.
const (
	liveSessionLease            = 60 * time.Second
	liveSessionRecoveryInterval = 15 * time.Second
	liveSessionRecoveryBatch    = 16
	// liveSessionRetention keeps finished rows for audit before deletion.
	liveSessionRetention = 7 * 24 * time.Hour
	// liveSessionRetentionEvery spaces the bounded retention sweeps.
	liveSessionRetentionEvery = time.Hour
)

// newLiveSessionOwner returns a unique fencing token for each acquisition,
// including when the same gateway process reclaims an expired session.
func newLiveSessionOwner() string { return "live-" + uuid.NewString() }

// liveSessionLifecycle holds the background-worker context monitors run
// under; it is cancelled at shutdown so monitors detach for adoption. The
// context is wrapped in a fixed type because atomic.Value rejects stores of
// different concrete types.
var liveSessionLifecycle atomic.Value

// liveLifecycleHolder is the fixed type stored in liveSessionLifecycle.
type liveLifecycleHolder struct{ ctx context.Context }

// SetLiveSessionLifecycleContext installs the background-worker lifecycle
// context that WebRTC session monitors run under, so shutdown detaches them
// for adoption instead of waiting for sessions that may last hours.
// Parameters: ctx is the worker context cancelled at shutdown. Returns: none.
func SetLiveSessionLifecycleContext(ctx context.Context) {
	if ctx != nil {
		liveSessionLifecycle.Store(liveLifecycleHolder{ctx: ctx})
	}
}

// liveSessionLifecycleContext returns the installed lifecycle context, or a
// never-cancelled one in tests and tools. Parameters: none. Returns: the ctx.
func liveSessionLifecycleContext() context.Context {
	if holder, ok := liveSessionLifecycle.Load().(liveLifecycleHolder); ok && holder.ctx != nil {
		return holder.ctx
	}
	return context.Background()
}

// liveSessionMonitor meters, funds, controls and settles one WebRTC session
// after its HTTP request ended. It never holds a gin context.
type liveSessionMonitor struct {
	record    *model.LiveSession
	relayMeta *meta.Meta
	pricing   quotautil.ComputeInput
	gate      *gptLiveSpendGate
	ledger    *realtime.OpenAILiveLedger
	identity  realtimeSettlementIdentity
	ctx       context.Context
	lg        glog.Logger
	started   time.Time
	leaseLost atomic.Bool
	persistMu sync.Mutex
}

// startLiveSessionMonitor runs m under the lifecycle context. Parameters: m
// is a monitor of an active session. Returns: immediately.
func startLiveSessionMonitor(m *liveSessionMonitor) {
	model.StartBackgroundWorker(liveSessionLifecycleContext(), m.run)
}

// setVideo records whether the SDP answer accepted video input. Parameters:
// video is the acceptance. Returns: none.
func (m *liveSessionMonitor) setVideo(video bool) {
	m.gate.mu.Lock()
	m.gate.video = video
	m.gate.mu.Unlock()
	if m.ledger == nil {
		m.ledger = realtime.NewOpenAILiveLedger()
	}
	m.ledger.SetVideo(video)
}

// durableReserve extends the reservation and the session row's reserved
// quota in one transaction, so no debit is ever untracked. Parameters: ctx
// bounds the write, chunk is the preferred increment and delta the
// shortfall. Returns: the debited amount or an error.
func (m *liveSessionMonitor) durableReserve(ctx context.Context, chunk, delta int64) (int64, error) {
	amount := max(delta, chunk)
	err := model.ExtendLiveSessionReservation(ctx, m.record.ID, m.record.LeaseOwner, m.record.TokenID, m.record.UserID, amount)
	if err != nil && amount > delta && !errors.Is(err, model.ErrLiveSessionLeaseLost) {
		amount = delta
		err = model.ExtendLiveSessionReservation(ctx, m.record.ID, m.record.LeaseOwner, m.record.TokenID, m.record.UserID, amount)
	}
	if err != nil {
		if errors.Is(err, model.ErrLiveSessionLeaseLost) {
			m.leaseLost.Store(true)
		}
		return 0, errors.Wrap(err, "extend GPT-Live session reservation")
	}
	return amount, nil
}

// persist checkpoints billable progress and renews the lease. Parameters:
// none. Returns: none; a lost lease stops this monitor without settling.
func (m *liveSessionMonitor) persist() {
	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	state, err := m.ledger.ExportState()
	if err != nil {
		return
	}
	_, committed := m.gate.snapshot()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.ctx), liveSpendTopUpTimeout)
	defer cancel()
	err = model.CheckpointLiveSession(ctx, m.record.ID, m.record.LeaseOwner, committed, string(state),
		time.Now().UTC().Add(liveSessionLease).UnixMilli())
	if errors.Is(err, model.ErrLiveSessionLeaseLost) {
		m.leaseLost.Store(true)
		m.lg.Warn("GPT-Live session lease lost; another instance owns it", zap.String("live_session_id", m.record.ID))
		return
	}
	if err != nil {
		m.lg.Warn("GPT-Live session checkpoint failed", zap.String("live_session_id", m.record.ID), zap.String("error", err.Error()))
	}
}

// run monitors the session until it ends or the gateway stops. Parameters:
// lifecycle is cancelled at shutdown. Returns: when monitoring finished.
func (m *liveSessionMonitor) run(lifecycle context.Context) {
	m.gate.reserve = m.durableReserve
	if m.ledger == nil {
		m.ledger = realtime.NewOpenAILiveLedger()
	}
	m.gate.restoreLedger(m.ledger)
	m.gate.Start(m.started)
	monitorCtx, cancel := context.WithCancel(lifecycle)
	defer cancel()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-monitorCtx.Done():
				return
			case <-ticker.C:
				if m.leaseLost.Load() {
					cancel()
					return
				}
			}
		}
	}()
	target := openai.LiveSidebandTargetFromMeta(m.relayMeta, m.record.ProviderSessionID)
	outcome := openai.RunLiveSideband(monitorCtx, m.lg, target, m.started, m.ledger, m.gate, m.persist)
	switch {
	case m.leaseLost.Load():
		// Another instance adopted the session; it settles it.
		return
	case outcome == openai.LiveSidebandDetached:
		m.persist()
		ctx, cancelRelease := context.WithTimeout(context.WithoutCancel(m.ctx), liveSpendTopUpTimeout)
		defer cancelRelease()
		if err := model.ReleaseLiveSessionLease(ctx, m.record.ID, m.record.LeaseOwner); err != nil {
			m.lg.Warn("GPT-Live session lease release failed", zap.String("live_session_id", m.record.ID), zap.String("error", err.Error()))
		}
		m.lg.Info("GPT-Live session detached for adoption", zap.String("live_session_id", m.record.ID))
	case outcome == openai.LiveSidebandGone:
		m.settleUnobserved(time.Now())
	default:
		state := m.exportState()
		m.ledger.Finish()
		m.gate.Finish(time.Now())
		m.settle(m.gate.settlement(), state)
	}
}

// exportState returns the restorable ledger state before Finish, or "" when
// it cannot be exported. Parameters: none. Returns: the JSON state.
func (m *liveSessionMonitor) exportState() string {
	state, err := m.ledger.ExportState()
	if err != nil {
		return ""
	}
	return string(state)
}

// settleUnobserved settles a session whose end the gateway did not observe:
// elapsed wall-clock time until end is billed as an upper bound. Parameters:
// end bounds the session. Returns: none.
func (m *liveSessionMonitor) settleUnobserved(end time.Time) {
	if m.ledger == nil {
		m.ledger = realtime.NewOpenAILiveLedger()
	}
	m.gate.restoreLedger(m.ledger)
	m.gate.Start(m.started)
	state := m.exportState()
	m.ledger.Finish()
	m.settle(m.gate.goneSettlement(end), state)
}

// settleUnstarted settles a session whose creation answer was never
// recorded: the browser never received the SDP answer, so the session could
// not run beyond initialization, and the admission hold bounds its charge.
// Parameters: none. Returns: none.
func (m *liveSessionMonitor) settleUnstarted() {
	if m.ledger == nil {
		m.ledger = realtime.NewOpenAILiveLedger()
	}
	m.gate.restoreLedger(m.ledger)
	m.gate.Start(m.started)
	state := m.exportState()
	m.ledger.Finish()
	m.gate.Finish(m.started)
	m.settle(m.gate.settlement(), state)
}

// settle freezes the final quota, then atomically commits the wallet adjustment
// and terminal session receipt. A failed write remains recoverable; a stale
// acquisition never touches the wallet.
func (m *liveSessionMonitor) settle(funding realtimeReservation, state string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.ctx), liveSpendTopUpTimeout)
	defer cancel()
	usage := &rmodel.Usage{Realtime: m.ledger.Ledger}
	detail, total, bill := buildRealtimeSettlement(m.lg, m.relayMeta, usage, funding, m.pricing, m.identity)
	if !bill {
		m.lg.Warn("GPT-Live session has no billable settlement", zap.String("live_session_id", m.record.ID))
		return
	}
	// Recovered settlements use the frozen total, not the time at which
	// recovery happens or a later provider-price configuration.
	if m.record.FinalQuota != nil {
		total = *m.record.FinalQuota
		detail.TotalQuota = total
		detail.QuotaDelta = total - funding.Reserved
	}
	_, committed := m.gate.snapshot()
	if err := m.persistSettlementPlan(ctx, state, committed, total); err != nil {
		m.lg.Warn("GPT-Live session settling mark failed", zap.String("live_session_id", m.record.ID), zap.Error(err))
		return
	}
	if err := model.CheckpointLiveSession(ctx, m.record.ID, m.record.LeaseOwner, committed, state, time.Now().UTC().Add(liveSessionLease).UnixMilli()); err != nil {
		m.lg.Warn("GPT-Live session settling lease renewal failed", zap.String("live_session_id", m.record.ID), zap.Error(err))
		return
	}
	detail.Ctx = ctx
	if err := billing.PostLiveSessionConsumeQuotaDetailed(detail, m.record.ID, m.record.LeaseOwner, model.LiveSessionSettled); err != nil {
		m.lg.Warn("GPT-Live session settlement failed; durable row remains recoverable", zap.String("live_session_id", m.record.ID), zap.Error(err))
		return
	}
	seconds, paused, _ := m.ledger.Snapshot()
	m.lg.Info("GPT-Live WebRTC session settled", zap.String("live_session_id", m.record.ID),
		zap.Float64("billable_seconds", seconds), zap.Float64("paused_seconds", paused),
		zap.Bool("final_usage_confirmed", m.ledger.Closed()), zap.Int64("quota", total))
}

// persistSettlementPlan retries a confirmed outcome while the acquisition
// still owns its lease. The plan write is idempotent; a fencing refusal is
// never retried. If all retries fail (or the process crashes before any write),
// the durable row deliberately remains conservative, not a guessed refusal.
func (m *liveSessionMonitor) persistSettlementPlan(ctx context.Context, state string, committed, total int64) error {
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		err = model.MarkLiveSessionSettling(ctx, m.record.ID, m.record.LeaseOwner, state, committed, total)
		if err == nil {
			return nil
		}
		if errors.Is(err, model.ErrLiveSessionLeaseLost) {
			m.leaseLost.Store(true)
			return errors.Wrap(err, "persist fenced live session settlement plan")
		}
		if attempt == 5 {
			break
		}
		timer := time.NewTimer(time.Duration(min(500, 50*(1<<attempt))) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Wrap(errors.Join(err, ctx.Err()), "persist live session settlement plan")
		case <-timer.C:
		}
	}
	return errors.Wrap(err, "persist live session settlement plan after bounded retries")
}

// refundRefused atomically returns the admission hold and journals the final
// audit record when the provider did not create a session.
func (m *liveSessionMonitor) refundRefused() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.ctx), liveSpendTopUpTimeout)
	defer cancel()
	if err := m.persistSettlementPlan(ctx, "", 0, 0); err != nil {
		m.lg.Warn("GPT-Live refusal refund plan failed", zap.String("live_session_id", m.record.ID), zap.Error(err))
		return
	}
	applied, err := model.SettleLiveSessionQuota(ctx, m.record.ID, m.record.LeaseOwner, m.record.TokenID, m.record.UserID, 0, model.LiveSessionFailed)
	if err != nil {
		m.lg.Warn("GPT-Live refusal refund failed; durable row remains recoverable", zap.String("live_session_id", m.record.ID), zap.Error(err))
		return
	}
	if applied {
		if err := model.CacheUpdateUserQuota(ctx, m.record.UserID); err != nil {
			m.lg.Warn("GPT-Live refund cache refresh failed", zap.Error(err))
		}
	}
	if err := model.DeliverLiveSessionLog(ctx, m.record.ID); err != nil {
		m.lg.Warn("GPT-Live refusal log remains pending for recovery", zap.Error(err))
	}
}

// RunLiveSessionRecovery adopts or settles GPT-Live WebRTC sessions whose
// owning gateway instance stopped renewing its lease. Parameters: ctx is the
// background-worker lifecycle context. Returns: when ctx is cancelled.
func RunLiveSessionRecovery(ctx context.Context) {
	ticker := time.NewTicker(liveSessionRecoveryInterval)
	defer ticker.Stop()
	var lastSweep time.Time
	for {
		recoverLiveSessions(ctx)
		if time.Since(lastSweep) >= liveSessionRetentionEvery && model.DB != nil {
			lastSweep = time.Now()
			cutoff := time.Now().UTC().Add(-liveSessionRetention).UnixMilli()
			if deleted, err := model.DeleteFinishedLiveSessions(ctx, cutoff, 1000); err != nil {
				logger.Logger.Warn("GPT-Live session retention sweep failed", zap.String("error", err.Error()))
			} else if deleted > 0 {
				logger.Logger.Debug("GPT-Live session retention sweep", zap.Int64("deleted", deleted))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// recoverLiveSessions claims expired leases once and resumes each session.
// Parameters: ctx is the lifecycle context. Returns: none.
func recoverLiveSessions(ctx context.Context) {
	if model.DB == nil {
		return
	}
	defer func() {
		if err := model.FlushLiveSessionLogs(ctx); err != nil {
			logger.Logger.Warn("GPT-Live pending financial log delivery failed", zap.Error(err))
		}
	}()
	now := time.Now().UTC()
	claimed, err := model.ClaimExpiredLiveSessions(ctx, newLiveSessionOwner(), now.UnixMilli(), liveSessionLease.Milliseconds(), liveSessionRecoveryBatch)
	if err != nil {
		logger.Logger.Warn("GPT-Live session recovery scan failed", zap.String("error", err.Error()))
	}
	for i := range claimed {
		record := claimed[i]
		monitor, err := adoptLiveSession(&record)
		if err != nil {
			logger.Logger.Error("GPT-Live session adoption failed", zap.String("live_session_id", record.ID), zap.Error(err))
			continue
		}
		switch record.State {
		case model.LiveSessionActive:
			if record.ProviderSessionID != "" && monitor.relayMeta.APIKey != "" {
				startLiveSessionMonitor(monitor)
				continue
			}
			monitor.settleUnobserved(time.Now())
		case model.LiveSessionCreating:
			monitor.settleUnstarted()
		default:
			if record.FinalQuota != nil && *record.FinalQuota == 0 && record.ProviderSessionID == "" {
				monitor.refundRefused()
				continue
			}
			// settling: the interrupted transaction did not commit; resume
			// using the recorded settlement plan, never a second wallet adjustment.
			if monitor.ledger.Closed() {
				state := monitor.exportState()
				monitor.ledger.Finish()
				monitor.gate.Finish(time.Now())
				monitor.settle(monitor.gate.settlement(), state)
				continue
			}
			monitor.settleUnobserved(time.Now())
		}
	}
}

// adoptLiveSession rebuilds a monitor from a claimed row. Parameters: record
// is the claimed session. Returns: the monitor or an error.
func adoptLiveSession(record *model.LiveSession) (*liveSessionMonitor, error) {
	lg := logger.Logger.With(zap.String("live_session_id", record.ID), zap.String("request_id", record.RequestID),
		zap.Int("user_id", record.UserID), zap.Int("token_id", record.TokenID), zap.Int("channel_id", record.ChannelID))
	ctx := gmw.SetLogger(context.Background(), lg)
	started := time.UnixMilli(record.StartedAtMs).UTC()
	relayMeta := &meta.Meta{Mode: relaymode.Live, ChannelId: record.ChannelID, ChannelUUID: record.ChannelUUID,
		ChannelType: record.ChannelType, APIType: channeltype.ToAPIType(record.ChannelType),
		UserId: record.UserID, UserUUID: record.UserUUID, TokenId: record.TokenID, TokenUUID: record.TokenUUID,
		TokenName: record.TokenName, OriginModelName: record.OriginModel, ActualModelName: record.Model, StartTime: started}
	var channelModelRatio, channelCompletionRatio map[string]float64
	var channelModelConfigs map[string]model.ModelConfigLocal
	if channel, err := model.GetChannelById(record.ChannelID, true); err == nil && channel != nil && channel.UUID == record.ChannelUUID {
		relayMeta.APIKey = strings.TrimSpace(channel.Key)
		relayMeta.BaseURL = channel.GetBaseURL()
		if relayMeta.BaseURL == "" && channel.Type >= 0 && channel.Type < len(channeltype.ChannelBaseURLs) {
			relayMeta.BaseURL = channeltype.ChannelBaseURLs[channel.Type]
		}
		if cfg, cfgErr := channel.LoadConfig(); cfgErr == nil {
			relayMeta.Config = cfg
		}
		channelModelRatio = channel.GetModelRatioFromConfigsWithContext(ctx)
		channelModelConfigs = channel.GetModelPriceConfigsWithContext(ctx)
		channelCompletionRatio = channel.GetCompletionRatioFromConfigsWithContext(ctx)
	} else {
		lg.Warn("GPT-Live session channel unavailable; the session will be settled conservatively")
	}
	pricingAdaptor := resolveRealtimePricingAdaptor(relayMeta)
	input := quotautil.ComputeInput{ModelName: record.Model,
		ModelRatio:        pricing.ResolveModelRatioAt(record.Model, channelModelConfigs, channelModelRatio, pricingAdaptor, started),
		ChannelModelRatio: channelModelRatio, GroupRatio: record.GroupRatio, ChannelModelConfigs: channelModelConfigs,
		ChannelCompletionRatio: channelCompletionRatio, PricingAdaptor: pricingAdaptor, RequestTime: started}
	gate, err := newDetachedGPTLiveSpendGate(ctx, lg, record.TokenID, record.UserID, input, record.Video)
	if err != nil {
		return nil, errors.Wrap(err, "price adopted GPT-Live session")
	}
	ledger, err := realtime.RestoreOpenAILiveLedger([]byte(record.LedgerState))
	if err != nil {
		lg.Warn("GPT-Live session ledger state unreadable; settling conservatively", zap.String("error", err.Error()))
		ledger = realtime.NewOpenAILiveLedger()
		record.ProviderSessionID = ""
	}
	ledger.SetVideo(record.Video)
	gate.restore(started, record.InitialQuota, record.ReservedQuota, record.CommittedQuota, record.BackendModel,
		record.BackendMaxOutput, ledger.PendingBackend())
	gate.restoreLedger(ledger)
	return &liveSessionMonitor{record: record, relayMeta: relayMeta, pricing: input, gate: gate, ledger: ledger,
		identity: realtimeSettlementIdentity{RequestID: record.RequestID, TraceID: record.TraceID, ProvisionalLogID: record.ProvisionalLogID},
		ctx:      ctx, lg: lg, started: started}, nil
}
