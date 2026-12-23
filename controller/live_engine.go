package controller

import (
	"context"
	"math"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/google/uuid"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/providerlink"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// liveEngineTimings bounds the accounting of one GPT-Live session or Realtime call.
type liveEngineTimings struct {
	// Heartbeat is the period of funding checks and durable checkpoints.
	Heartbeat time.Duration
	// Lease is how long one checkpoint vouches for the owning instance, and
	// Lookahead the session time funded beyond elapsed time. They are equal, so an
	// owner that cannot reach the database stops its session no later than another
	// instance may claim it.
	Lease, Lookahead time.Duration
	// Lifetime is the longest session the gateway keeps open.
	Lifetime time.Duration
	// Write bounds one durable write.
	Write time.Duration
	// ReplayWindow is the event history the provider replays on attach. CallSpacing and
	// DecisionSpacing are the shortest assumed distances between backend calls, and
	// between Decisions evaluations, that ran while the gateway could not observe the
	// session.
	ReplayWindow, CallSpacing, DecisionSpacing time.Duration
	// ReceiptRecovery bounds the search for missing backend receipts.
	ReceiptRecovery time.Duration
	// SettleRetry spaces repeated settlement writes.
	SettleRetry time.Duration
	// Link bounds the silence of a WebSocket session's provider connection.
	Link     providerlink.Timings
	Sideband openai.LiveSidebandTimings
	// Call bounds a Realtime call.
	Call realtimeCallTimings
}

// defaultLiveEngineTimings returns the production bounds. It takes no parameters.
func defaultLiveEngineTimings() liveEngineTimings {
	return liveEngineTimings{Heartbeat: 10 * time.Second, Lease: time.Minute, Lookahead: time.Minute,
		Lifetime: 2 * time.Hour, Write: 10 * time.Second, ReplayWindow: 3 * time.Second, CallSpacing: 10 * time.Second, DecisionSpacing: time.Second,
		ReceiptRecovery: 15 * time.Second, SettleRetry: 2 * time.Second, Link: providerlink.DefaultTimings(), Sideband: openai.DefaultLiveSidebandTimings(),
		Call: defaultRealtimeCallTimings()}
}

// liveTimings holds the bounds given to new engines; tests shorten them.
var liveTimings atomic.Pointer[liveEngineTimings]

// currentLiveTimings returns the bounds for a new engine. It takes no parameters.
func currentLiveTimings() liveEngineTimings {
	if configured := liveTimings.Load(); configured != nil {
		return *configured
	}
	return defaultLiveEngineTimings()
}

// retry repeats a durable write that later work depends on. Parameters: ctx is not bound
// to a request and write writes within its context. Returns: the last error; a lost lease
// is final.
func (t liveEngineTimings) retry(ctx context.Context, write func(context.Context) error) error {
	for attempt := 1; ; attempt++ {
		writeCtx, cancel := context.WithTimeout(ctx, t.Write)
		err := write(writeCtx)
		cancel()
		if err == nil || attempt == liveActivationAttempts || errors.Is(err, model.ErrLiveSessionLeaseLost) {
			return err
		}
		time.Sleep(t.SettleRetry / 4)
	}
}

const (
	// liveSessionInit is the initialization time a session may bill before it
	// starts running.
	liveSessionInit = 15 * time.Second
	// liveExpiryMargin covers clock differences around a session expiry that the
	// provider did not state.
	liveExpiryMargin = 5 * time.Minute
	// liveBackendContext is the largest input one delegated call can carry: the
	// GPT-Live context window. It prices a started call without a receipt.
	liveBackendContext = 128 << 10
	// liveBackendTypicalInput prices an assumed call for which nothing at all was
	// observed, unless the session already showed a larger one.
	liveBackendTypicalInput = 32 << 10
	// liveDecisionTypicalInput prices an assumed Decisions evaluation, unless the
	// session already showed a larger one.
	liveDecisionTypicalInput = 8 << 10
	// liveWarmUpTypicalInput is the part of a hidden backend warm-up that the caller did
	// not write. The first delegated response of a session without instructions and tools
	// reported 424 and 445 input tokens, its question included.
	liveWarmUpTypicalInput = 512
)

// liveEngine is the controller-owned accounting of one GPT-Live session on any
// transport: it meters provider events, funds the session ahead of time from a
// durable reservation, checkpoints its evidence under a fenced lease and settles
// exactly once. Admission, funding and settlement use one pricing function, so a
// charge can never miss a cost that funding knew about. It implements
// openai.LiveControl and never retains a gin context.
type liveEngine struct {
	liveHold
	pricing quotautil.ComputeInput
	tools   liveToolPricer

	// The hold's mutex guards every field below.
	ledger *realtime.OpenAILiveLedger
	// gapStart is the instant from which provider events may have been missed, zero while
	// the session is observed. gapCalls and gapDecisions are the backend calls and
	// Decisions already assumed for that gap.
	gapStart               time.Time
	gapCalls, gapDecisions int
	// detachedAt is when the provider connection was found lost, zero while it is
	// attached. A connection that was silent before has an earlier gapStart.
	detachedAt time.Time
}

// newLiveOwner returns a lease owner that no other acquisition uses, so a stale
// writer can never match a session that was claimed again. It takes no parameters.
func newLiveOwner() string { return "live-" + uuid.NewString() }

// Expiry returns the latest instant at which the provider session can still run.
// It takes no parameters.
func (e *liveEngine) Expiry() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.expiryLocked()
}

// expiryLocked is Expiry for a caller that holds e.mu.
func (e *liveEngine) expiryLocked() time.Time {
	if _, expiresAt := e.ledger.Session(); expiresAt > 0 {
		return time.Unix(expiresAt, 0).UTC()
	}
	if e.record.ExpiresAtMs > 0 {
		return time.UnixMilli(e.record.ExpiresAtMs).UTC()
	}
	return e.started.Add(e.timings.Lifetime + liveExpiryMargin)
}

// Observe meters one provider frame, then funds and persists what it changed.
// Parameters: message is the raw frame. Returns: whether final usage is confirmed.
func (e *liveEngine) Observe(message []byte) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	progress, err := e.ledger.Observe(message)
	if errors.Is(err, realtime.ErrLedgerLimit) {
		e.Stop(&openai.LiveStop{Code: "live_billing_capacity", Message: "the GPT-Live session reached the gateway's billing capacity"})
	} else if err != nil {
		e.lg.Warn("GPT-Live usage event needs reconciliation", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
	}
	if !e.activated {
		e.activateLocked()
	}
	if progress.Changed {
		e.fundLocked(time.Now())
		e.checkpointLocked()
	}
	return e.ledger.Closed()
}

// declareTools records the prices of newly admitted hosted tools. Parameters: prices
// lists tool price names. Returns: none.
func (e *liveEngine) declareTools(prices []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ledger.DeclareTools(prices)
}

// Attached marks the start of a period in which provider events are observed.
// Backend work that may have run since the last one is assumed. It takes no
// parameters.
func (e *liveEngine) Attached() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	assumed := e.accountGapLocked(now)
	e.gapStart, e.gapCalls, e.gapDecisions, e.detachedAt = time.Time{}, 0, 0, time.Time{}
	if assumed {
		e.fundLocked(now)
		e.checkpointLocked()
	}
}

// Detached marks the end of an observed period. Parameters: since is the instant from
// which provider events may have been missed. Returns: none.
func (e *liveEngine) Detached(since time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gapStart.IsZero() {
		e.gapStart, e.gapCalls, e.gapDecisions, e.detachedAt = since, 0, 0, time.Now()
	}
}

// accountGapLocked assumes the backend calls and Decisions that may have run while the
// session was not observed. The provider replays only the last seconds of events and
// offers no other source for missed receipts. Parameters: now ends the measured gap; the
// caller holds e.mu. Returns: whether new work was assumed.
func (e *liveEngine) accountGapLocked(now time.Time) bool {
	if e.gapStart.IsZero() || e.ledger.Closed() {
		return false
	}
	if expiry := e.expiryLocked(); now.After(expiry) {
		// The provider had ended the session by then.
		now = expiry
	}
	gap := now.Sub(e.gapStart)
	if gap <= e.timings.ReplayWindow {
		return false
	}
	calls, decisions := 0, 0
	if e.ledger.Backend().Model != "" {
		calls = max(int(math.Ceil(gap.Seconds()/e.timings.CallSpacing.Seconds()))-e.gapCalls, 0)
	}
	if e.ledger.Deciding() {
		decisions = max(int(math.Ceil(gap.Seconds()/e.timings.DecisionSpacing.Seconds()))-e.gapDecisions, 0)
	}
	e.ledger.AddUnobservedCalls(calls)
	e.ledger.AddUnobservedDecisions(decisions)
	e.gapCalls, e.gapDecisions = e.gapCalls+calls, e.gapDecisions+decisions
	return calls+decisions > 0
}

// activateLocked records the provider session of a WebSocket session once the
// provider names it. Other transports learn it from the creation response. The
// caller holds e.mu; a failed write is retried by the next heartbeat.
func (e *liveEngine) activateLocked() {
	id, _ := e.ledger.Session()
	if id == "" || e.isLost() {
		return
	}
	if !openai.ValidLiveSessionID(id) {
		// It is recorded for operators only on this transport.
		e.activated = true
		e.lg.Warn("GPT-Live provider session id is not storable", zap.String("live_session_id", e.id))
		return
	}
	if err := e.activateAs(id, e.record.Video); err != nil {
		e.lg.Warn("GPT-Live session activation failed", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
	}
}

// startHeartbeat begins periodic funding and checkpoints. It takes no parameters;
// haltHeartbeat must follow.
func (e *liveEngine) startHeartbeat() { e.startBeats(e.beat) }

// beat funds elapsed time, bounds the session lifetime and renews the lease. While a
// settlement waits for receipts it only renews the lease, because that is not session
// time. Parameters: now is the tick time. Returns: none.
func (e *liveEngine) beat(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.finishing {
		e.checkpointLocked()
		return
	}
	if now.Sub(e.started) >= e.timings.Lifetime {
		e.Stop(&openai.LiveStop{Code: "session_lifetime_exceeded", Message: "the GPT-Live session reached the gateway's maximum duration"})
	}
	if !e.activated {
		e.activateLocked()
	}
	e.accountGapLocked(now)
	e.fundLocked(now)
	e.checkpointLocked()
	if e.record.Transport == model.LiveTransportWebSocket && now.After(e.leaseUntil) {
		// Past its lease another instance may settle this session as abandoned.
		e.Stop(&openai.LiveStop{Code: "billing_unavailable", Message: "the gateway cannot record the GPT-Live session usage"})
	}
}

// fundLocked keeps the reservation ahead of the session's cost. Parameters: now is
// the current time; the caller holds e.mu. Returns: none; a session that cannot be
// funded is stopped.
func (e *liveEngine) fundLocked(now time.Time) {
	if e.finishing || e.ledger.Closed() || e.isStopping() {
		// Settlement charges the full cost of the remaining drain.
		return
	}
	quote := e.quoteLocked(now, e.timings.Lookahead)
	if quote.result.UnpricedUsage {
		e.lg.Warn("GPT-Live session cost cannot be priced", zap.String("live_session_id", e.id),
			zap.Strings("billing_issues", quote.result.BillingIssues))
		e.Stop(&openai.LiveStop{Code: "billing_unavailable", Message: "the gateway cannot price this GPT-Live session any more"})
		return
	}
	e.coverLocked(quote.result.TotalQuota, e.incrementLocked, func() int64 { return e.quoteLocked(now, 0).result.TotalQuota })
}

// incrementLocked returns the preferred top-up: one lookahead of session time, which
// limits database writes to about one per lookahead. The caller holds e.mu.
func (e *liveEngine) incrementLocked() int64 {
	record := realtime.Record{Duration: true, Seconds: e.timings.Lookahead.Seconds()}
	if e.record.Video {
		record.VideoSeconds = record.Seconds
	}
	quota, _ := priceRealtimeRecords(e.pricing, e.pricing.GroupRatio, record)
	return quota
}

// checkpointLocked persists the evidence and renews the lease. The caller holds
// e.mu; a failed write is retried by the next heartbeat.
func (e *liveEngine) checkpointLocked() {
	if e.isLost() {
		return
	}
	state, err := e.ledger.ExportState()
	if err != nil {
		e.lg.Error("GPT-Live session state cannot be exported", zap.String("live_session_id", e.id), zap.Error(err))
		return
	}
	_, expiresAt := e.ledger.Session()
	e.persistLocked(state, e.quoteLocked(time.Now(), 0).result.TotalQuota, expiresAt)
}

// detach hands a running session to the next instance: it persists the evidence
// and ends the lease. It takes no parameters.
func (e *liveEngine) detach() {
	e.haltHeartbeat()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.accountGapLocked(time.Now())
	e.checkpointLocked()
	e.releaseLocked()
}
