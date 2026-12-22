package model

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/identity"
)

// Live session lifecycle states. creating and active are open states that hold
// a lease. settled and failed are terminal: each is written together with its
// wallet adjustment, so no state exists in which money moved but the row does
// not say so.
const (
	LiveSessionCreating = "creating"
	LiveSessionActive   = "active"
	LiveSessionSettled  = "settled"
	LiveSessionFailed   = "failed"
)

// Live session transports. A WebSocket session's primary connection runs
// through the gateway process and dies with it; WebRTC and SIP sessions keep
// running without the gateway and are resumed through their sideband.
const (
	LiveTransportWebSocket = "websocket"
	LiveTransportWebRTC    = "webrtc"
	LiveTransportSIP       = "sip"
)

// LiveSurfaceRealtime is the Surface of a Realtime API call over WebRTC or SIP. A GPT-Live
// session has an empty one. Both APIs use the same kind of provider ID, so an ID alone
// does not tell which endpoints control a session.
const LiveSurfaceRealtime = "realtime"

// LiveWebhookNotExpected is the WebhookAtMs of a session for which the provider
// documents no webhook, so its absence says nothing about the channel's endpoint.
const LiveWebhookNotExpected int64 = -1

const (
	// LiveSessionIDPrefix marks gateway-issued live session IDs.
	LiveSessionIDPrefix = "ls_"
	// MaxLiveSessionLedgerState bounds the persisted realtime ledger JSON (bytes).
	MaxLiveSessionLedgerState = 2 << 20
	// DefaultLiveSessionClaimLimit is the recovery batch used when limit <= 0.
	DefaultLiveSessionClaimLimit = 16
	// MaxLiveSessionClaimLimit caps one recovery batch.
	MaxLiveSessionClaimLimit = 100
	// MaxLiveSessionLeaseMs caps how far in the future any lease may end, so a
	// unit bug (seconds vs nanoseconds) cannot pin a session to one owner forever.
	MaxLiveSessionLeaseMs = int64(time.Hour / time.Millisecond)
	// maxLiveSessionQuota bounds every quota amount so sums cannot overflow.
	maxLiveSessionQuota = int64(math.MaxInt64 / 4)
	// maxLiveSessionOwner is the lease_owner column size.
	maxLiveSessionOwner = 64
)

// ErrLiveSessionLeaseLost is returned when a fenced live session write matches
// no row: another monitor acquired the session, or it already reached a terminal
// state.
var ErrLiveSessionLeaseLost = errors.New("live session lease is no longer owned")

var (
	liveSessionIDPattern         = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
	liveProviderSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// LiveSession is the durable record of one GPT-Live session on any transport, or of one
// Realtime call. The owner that holds the expiring lease extends the quota reservation, checkpoints
// the usage ledger and settles billing. A crashed or restarted instance's
// sessions are claimed through ClaimExpiredLiveSessions. Credentials are never
// stored here.
type LiveSession struct {
	ID                string  `gorm:"column:id;primaryKey;size:40" json:"-"`
	ProviderSessionID string  `gorm:"column:provider_session_id;size:128;index:idx_live_sessions_provider_session_id" json:"-"`
	UserID            int     `gorm:"column:user_id;not null" json:"-"`
	UserUUID          string  `gorm:"column:user_uuid;size:36" json:"-"`
	TokenID           int     `gorm:"column:token_id;not null" json:"-"`
	TokenUUID         string  `gorm:"column:token_uuid;size:36" json:"-"`
	TokenName         string  `gorm:"column:token_name;size:64" json:"-"`
	Username          string  `gorm:"column:username;size:64" json:"-"`
	ChannelID         int     `gorm:"column:channel_id;not null" json:"-"`
	ChannelUUID       string  `gorm:"column:channel_uuid;size:36;index:idx_live_sessions_webhook,priority:1" json:"-"`
	ChannelType       int     `gorm:"column:channel_type" json:"-"`
	Model             string  `gorm:"column:model;size:128" json:"-"`
	OriginModel       string  `gorm:"column:origin_model;size:128" json:"-"`
	BackendModel      string  `gorm:"column:backend_model;size:256" json:"-"`
	BackendMaxOutput  int64   `gorm:"column:backend_max_output" json:"-"`
	Video             bool    `gorm:"column:video" json:"-"`
	GroupRatio        float64 `gorm:"column:group_ratio" json:"-"`
	RequestID         string  `gorm:"column:request_id;size:64" json:"-"`
	TraceID           string  `gorm:"column:trace_id;size:64" json:"-"`
	ProvisionalLogID  int     `gorm:"column:provisional_log_id" json:"-"`
	StartedAtMs       int64   `gorm:"column:started_at_ms;index:idx_live_sessions_webhook,priority:3" json:"-"`
	InitialQuota      int64   `gorm:"column:initial_quota" json:"-"`
	ReservedQuota     int64   `gorm:"column:reserved_quota" json:"-"`
	CommittedQuota    int64   `gorm:"column:committed_quota" json:"-"`
	// LedgerState uses a size above 64 KiB (like AsyncTask payloads) so GORM
	// emits MEDIUMTEXT on MySQL, varchar(2097152) on PostgreSQL and TEXT on
	// SQLite; a plain TEXT column holds only 64 KiB on MySQL.
	LedgerState string `gorm:"column:ledger_state;size:2097152" json:"-"`
	// Transport names how the session's primary connection runs (a
	// LiveTransport* constant); only sessions whose primary connection does not
	// pass through the gateway can be resumed by another instance.
	Transport string `gorm:"column:transport;size:16" json:"-"`
	// Surface is the provider API of the session: empty (or NULL in a row from before the
	// column existed) for GPT-Live, or LiveSurfaceRealtime.
	Surface string `gorm:"column:surface;size:16" json:"-"`
	// ExpiresAtMs is the provider's own session expiry (0 when unknown); an
	// unobserved session cannot bill beyond it.
	ExpiresAtMs int64 `gorm:"column:expires_at_ms" json:"-"`
	// FinalQuota, SettlementLog and the Log* columns are written with the wallet
	// adjustment, so the consume log is a retryable projection of a settled row. An open
	// row has a SettlementLog only when PlanLiveSessionRefund recorded its refund.
	FinalQuota         int64  `gorm:"column:final_quota" json:"-"`
	SettlementLog      string `gorm:"column:settlement_log;size:2097152" json:"-"`
	LogRecorded        bool   `gorm:"column:log_recorded;index:idx_live_sessions_log,priority:1" json:"-"`
	LogNextAttemptAtMs int64  `gorm:"column:log_next_attempt_at_ms;index:idx_live_sessions_log,priority:2" json:"-"`
	LogFailures        int    `gorm:"column:log_failures" json:"-"`
	State              string `gorm:"column:state;size:16;not null;index:idx_live_sessions_due,priority:1" json:"-"`
	LeaseOwner         string `gorm:"column:lease_owner;size:64" json:"-"`
	LeaseUntilMs       int64  `gorm:"column:lease_until_ms;index:idx_live_sessions_due,priority:2" json:"-"`
	// WebhookAtMs is when the provider's webhook announced the session, zero while it
	// has not, or LiveWebhookNotExpected.
	WebhookAtMs int64 `gorm:"column:webhook_at_ms;index:idx_live_sessions_webhook,priority:2" json:"-"`
	// VouchedUntilMs is the latest instant to which an owner that observed the session
	// let it run. Unlike the lease, a claim by another instance does not move it.
	VouchedUntilMs int64 `gorm:"column:vouched_until_ms" json:"-"`
	// ChannelPricing holds the prices the session was admitted at (LivePricingSnapshot)
	// while it is open, and is empty for a session that recorded none.
	ChannelPricing string `gorm:"column:channel_pricing;size:2097152" json:"-"`
	CreatedAtMs    int64  `gorm:"column:created_at_ms;autoCreateTime:milli" json:"-"`
	UpdatedAtMs    int64  `gorm:"column:updated_at_ms;autoUpdateTime:milli" json:"-"`
}

// TableName returns "live_sessions", the table that stores LiveSession rows.
func (LiveSession) TableName() string { return "live_sessions" }

// NewLiveSessionID returns a random opaque gateway live session ID ("ls_" plus a
// UUID); it is not the provider's session ID.
func NewLiveSessionID() string { return LiveSessionIDPrefix + uuid.NewString() }

// ReserveLiveSession debits s.InitialQuota from the payer and inserts s in
// state creating with the caller's LeaseOwner and LeaseUntilMs, in ONE
// transaction: a crash can neither lose the hold nor leave an unfunded row. An
// empty ID is replaced by NewLiveSessionID. Display-only snapshots (token name,
// username, request and trace IDs) are clipped to their column sizes;
// authoritative fields are validated. Parameters: ctx bounds the write and s is
// the session to persist, updated in place with its ID, state, reserved quota
// and timestamps. Returns: an errkind.Quota error on insufficient balance, or
// another wrapped error on invalid input or a failed write.
func ReserveLiveSession(ctx context.Context, s *LiveSession) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	if s == nil {
		return errors.New("live session is nil")
	}
	if s.ID == "" {
		s.ID = NewLiveSessionID()
	}
	s.ReservedQuota, s.VouchedUntilMs = s.InitialQuota, s.LeaseUntilMs
	s.TokenName = clipLiveSessionSnapshot(s.TokenName, 64)
	s.Username = clipLiveSessionSnapshot(s.Username, 64)
	s.RequestID = clipLiveSessionSnapshot(s.RequestID, 64)
	s.TraceID = clipLiveSessionSnapshot(s.TraceID, 64)
	now := time.Now().UTC().UnixMilli()
	if err := validateNewLiveSession(s, now); err != nil {
		return errors.Wrap(err, "validate new live session")
	}
	s.State = LiveSessionCreating
	s.CreatedAtMs, s.UpdatedAtMs = now, now
	var tokenKey string
	err := runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		tokenKey = ""
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(s).Error; err != nil {
				return errors.Wrap(err, "insert live session")
			}
			if s.InitialQuota == 0 {
				return nil
			}
			key, err := debitLiveSessionWallet(tx, s.TokenID, s.UserID, s.InitialQuota)
			tokenKey = key
			return err
		}))
	})
	if err != nil {
		return errors.Wrap(err, "reserve live session")
	}
	if tokenKey != "" {
		refreshLiveSessionPayerCaches(ctx, s.ID, s.UserID, tokenKey)
	}
	return nil
}

// ActivateLiveSession records the provider session after the SDP exchange.
// The write is fenced by state creating and lease_owner = owner. An owner whose
// confirmation was lost may repeat it with the same provider session. Parameters:
// ctx bounds the write, id/owner identify the session and its lease holder,
// providerSessionID is the provider's session ID ([A-Za-z0-9_-]{1,128}), video
// reports whether the SDP answer accepted video input and leaseUntilMs is the
// renewed lease end (UTC milliseconds). Returns: ErrLiveSessionLeaseLost
// (wrapped) when the fence matches no row, or another wrapped error.
func ActivateLiveSession(ctx context.Context, id, owner, providerSessionID string, video bool, leaseUntilMs int64) error {
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "activate live session")
	}
	if !liveProviderSessionIDPattern.MatchString(providerSessionID) {
		return errors.New("activate live session: invalid provider session id")
	}
	if err := validateLiveSessionLeaseUntil(leaseUntilMs, time.Now().UTC().UnixMilli()); err != nil {
		return errors.Wrap(err, "activate live session")
	}
	return guardedLiveSessionUpdate(ctx, "activate live session",
		"id = ? AND lease_owner = ? AND (state = ? OR (state = ? AND provider_session_id = ?))",
		[]any{id, owner, LiveSessionCreating, LiveSessionActive, providerSessionID},
		map[string]any{"provider_session_id": providerSessionID, "video": video, "state": LiveSessionActive,
			"lease_until_ms": leaseUntilMs, "vouched_until_ms": leaseUntilMs})
}

// LiveSessionCheckpoint is the durable progress of a running session.
type LiveSessionCheckpoint struct {
	// CommittedQuota is the quota the session would cost if it ended now.
	CommittedQuota int64
	// LedgerState is the exported usage ledger (empty or valid JSON, at most
	// MaxLiveSessionLedgerState bytes).
	LedgerState string
	// LeaseUntilMs is the renewed lease end (UTC milliseconds).
	LeaseUntilMs int64
	// ExpiresAtMs is the provider's session expiry; zero leaves the stored value.
	ExpiresAtMs int64
	// Vouched reports that the owner observes the running session, so the renewed lease
	// also becomes LiveSession.VouchedUntilMs.
	Vouched bool
}

// CheckpointLiveSession renews the lease and stores progress. It is fenced by an
// open state and lease_owner = owner. Owners are unique per acquisition, so an
// owner whose lease expired but was not claimed may renew it, while a claimed
// session rejects its old owner. Parameters: ctx bounds the write, id/owner
// identify the session and lease holder and point is the progress. Returns:
// ErrLiveSessionLeaseLost (wrapped) when the fence matches no row, or another
// wrapped error.
func CheckpointLiveSession(ctx context.Context, id, owner string, point LiveSessionCheckpoint) error {
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "checkpoint live session")
	}
	if err := validateLiveSessionQuota(point.CommittedQuota); err != nil {
		return errors.Wrap(err, "checkpoint live session committed quota")
	}
	if err := validateLiveSessionLedger(point.LedgerState); err != nil {
		return errors.Wrap(err, "checkpoint live session")
	}
	if err := validateLiveSessionLeaseUntil(point.LeaseUntilMs, time.Now().UTC().UnixMilli()); err != nil {
		return errors.Wrap(err, "checkpoint live session")
	}
	values := map[string]any{"committed_quota": point.CommittedQuota, "ledger_state": point.LedgerState, "lease_until_ms": point.LeaseUntilMs}
	if point.ExpiresAtMs > 0 {
		values["expires_at_ms"] = point.ExpiresAtMs
	}
	if point.Vouched {
		values["vouched_until_ms"] = point.LeaseUntilMs
	}
	return guardedLiveSessionUpdate(ctx, "checkpoint live session", "id = ? AND state IN ? AND lease_owner = ?",
		[]any{id, []string{LiveSessionCreating, LiveSessionActive}, owner}, values)
}

// AttachLiveSessionLog links the provisional consume log that settlement will
// finalize. Parameters: ctx bounds the write, id/owner identify the session and
// lease holder and logID is the provisional log row. Returns:
// ErrLiveSessionLeaseLost (wrapped) or another wrapped error.
func AttachLiveSessionLog(ctx context.Context, id, owner string, logID int) error {
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "attach live session log")
	}
	if logID <= 0 {
		return errors.New("attach live session log: invalid log id")
	}
	return guardedLiveSessionUpdate(ctx, "attach live session log", "id = ? AND state IN ? AND lease_owner = ?",
		[]any{id, []string{LiveSessionCreating, LiveSessionActive}, owner}, map[string]any{"provisional_log_id": logID})
}

// ExtendLiveSessionReservation debits amount from the session's token and its
// user and adds it to reserved_quota in ONE transaction. The session write is
// fenced by id, lease_owner = owner, state IN (creating, active) and the
// session's own token and user IDs; the debit reuses the PreConsumeTokenQuota
// checks and adjustPostConsumeQuota. Either both change or neither does. After
// commit the token cache is invalidated and the cached user quota decreased;
// cache drift is logged at WARN and never fails the call. Parameters: ctx bounds
// the work, id/owner identify the session and lease holder, tokenID/userID are
// the payer and amount is the non-negative quota to add (zero only verifies the
// fence). Returns: ErrLiveSessionLeaseLost (wrapped) when the fence matches no
// row, an errkind.Quota error on insufficient balance, or another wrapped error.
func ExtendLiveSessionReservation(ctx context.Context, id, owner string, tokenID, userID int, amount int64) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "extend live session reservation")
	}
	if tokenID <= 0 || userID <= 0 {
		return errors.Errorf("extend live session reservation: invalid token %d or user %d", tokenID, userID)
	}
	if err := validateLiveSessionQuota(amount); err != nil {
		return errors.Wrap(err, "extend live session reservation amount")
	}
	var tokenKey string
	err := runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		tokenKey = ""
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// The session row is written first: a lost lease never touches the
			// wallet, and SQLite takes its write lock before the reads below.
			if err := applyGuardedLiveSessionUpdate(tx,
				"id = ? AND lease_owner = ? AND state IN ? AND token_id = ? AND user_id = ?",
				[]any{id, owner, []string{LiveSessionCreating, LiveSessionActive}, tokenID, userID},
				map[string]any{"reserved_quota": gorm.Expr("reserved_quota + ?", amount)}); err != nil {
				return err
			}
			if amount == 0 {
				return nil
			}
			key, err := debitLiveSessionWallet(tx, tokenID, userID, amount)
			if err != nil {
				return err
			}
			tokenKey = key
			return nil
		}))
	})
	if err != nil {
		return errors.Wrap(err, "extend live session reservation")
	}
	if amount == 0 {
		return nil
	}
	refreshLiveSessionPayerCaches(ctx, id, userID, tokenKey)
	return nil
}

// debitLiveSessionWallet debits amount from the token and its user inside tx
// with the same checks and classified errors as PreConsumeTokenQuota.
// Parameters: tx is the enclosing transaction, tokenID/userID identify the
// payer and amount is the positive debit. Returns: the token key for cache
// invalidation, or a wrapped error (errkind.Quota on insufficient balance).
func debitLiveSessionWallet(tx *gorm.DB, tokenID, userID int, amount int64) (string, error) {
	token, err := checkLiveSessionWallet(tx, tokenID, userID, amount, amount)
	if err != nil {
		return "", err
	}
	if err := adjustPostConsumeQuota(tx, &token, amount); err != nil {
		return "", identity.Tag(errors.Wrap(err, "reserve live session quota"), token.Ref(), token.OwnerRef())
	}
	return token.Key, nil
}

// checkLiveSessionWallet reports whether a token and its user can pay now. Parameters: tx
// is a handle or transaction, tokenID/userID identify the payer, tokenAmount is the quota
// needed from the token when it is limited and userAmount the quota needed from the user.
// Returns: the token, or a wrapped error (errkind.Quota on insufficient balance).
func checkLiveSessionWallet(tx *gorm.DB, tokenID, userID int, tokenAmount, userAmount int64) (Token, error) {
	var token Token
	if err := tx.Where("id = ? AND user_id = ?", tokenID, userID).Take(&token).Error; err != nil {
		return token, identity.Tag(errors.Wrapf(err, "load live session token %d", tokenID), identity.NewTokenRef(tokenID, "", ""))
	}
	if !token.UnlimitedQuota && token.RemainQuota < tokenAmount {
		return token, errkind.Quota(identity.Tag(
			errors.Errorf("insufficient token quota: required=%d, available=%d, tokenId=%d", tokenAmount, token.RemainQuota, tokenID),
			token.Ref(), token.OwnerRef()))
	}
	var userQuota int64
	if err := tx.Model(&User{}).Select("quota").Where("id = ?", userID).Row().Scan(&userQuota); err != nil {
		return token, identity.Tag(errors.Wrapf(err, "load live session user quota %d", userID), token.Ref(), token.OwnerRef())
	}
	if userQuota < userAmount {
		return token, errkind.Quota(identity.Tag(
			errors.Errorf("insufficient user quota: required=%d, available=%d, userId=%d, tokenId=%d", userAmount, userQuota, userID, tokenID),
			token.Ref(), token.OwnerRef()))
	}
	return token, nil
}

// ClaimExpiredLiveSessions adopts open sessions whose lease has expired. It
// reads at most limit rows with state IN (creating, active) and
// lease_until_ms <= nowMs, oldest lease first, then claims each with a
// compare-and-swap on the exact lease it read, so concurrent claimers never both
// win the same row. Parameters: ctx bounds the work, owner is the new lease
// holder, nowMs is the current UTC time in milliseconds, leaseMs the new lease
// length (1..MaxLiveSessionLeaseMs) and limit the batch size (<= 0 means
// DefaultLiveSessionClaimLimit, capped at MaxLiveSessionClaimLimit). Returns:
// the rows this call claimed, with updated lease fields, and a wrapped error.
// When a claim write fails midway, rows claimed so far are returned with the
// error; the caller should still monitor them (otherwise they become claimable
// again after leaseMs).
func ClaimExpiredLiveSessions(ctx context.Context, owner string, nowMs int64, leaseMs int64, limit int) ([]LiveSession, error) {
	if DB == nil {
		return nil, errors.New("live session database unavailable")
	}
	if err := validateLiveSessionOwner(owner); err != nil {
		return nil, errors.Wrap(err, "claim expired live sessions")
	}
	if nowMs <= 0 || leaseMs <= 0 || leaseMs > MaxLiveSessionLeaseMs {
		return nil, errors.Errorf("claim expired live sessions: invalid now %d or lease %d", nowMs, leaseMs)
	}
	if limit <= 0 {
		limit = DefaultLiveSessionClaimLimit
	}
	limit = min(limit, MaxLiveSessionClaimLimit)
	var candidates []LiveSession
	if err := DB.WithContext(ctx).
		Where("state IN ? AND lease_until_ms <= ?", []string{LiveSessionCreating, LiveSessionActive}, nowMs).
		Order("lease_until_ms ASC").Limit(limit).Find(&candidates).Error; err != nil {
		return nil, errors.Wrap(err, "find expired live sessions")
	}
	leaseUntil := nowMs + leaseMs
	claimed := make([]LiveSession, 0, len(candidates))
	for i := range candidates {
		candidate := candidates[i]
		var affected int64
		err := runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
			result := DB.WithContext(ctx).Model(&LiveSession{}).
				Where("id = ? AND state = ? AND lease_owner = ? AND lease_until_ms = ? AND lease_until_ms <= ?",
					candidate.ID, candidate.State, candidate.LeaseOwner, candidate.LeaseUntilMs, nowMs).
				// updated_at_ms keeps naming the last durable observation, from which
				// the new owner measures the unobserved gap.
				UpdateColumns(map[string]any{"lease_owner": owner, "lease_until_ms": leaseUntil})
			if result.Error != nil {
				return errors.WithStack(result.Error)
			}
			affected = result.RowsAffected
			return nil
		})
		if err != nil {
			return claimed, errors.Wrapf(err, "claim expired live session %s", candidate.ID)
		}
		if affected != 1 {
			continue
		}
		candidate.LeaseOwner, candidate.LeaseUntilMs = owner, leaseUntil
		claimed = append(claimed, candidate)
	}
	return claimed, nil
}

// ReleaseLiveSessionLease ends the caller's lease immediately (lease_until_ms =
// 0) so another instance can adopt the session without waiting, e.g. on
// graceful shutdown. The owner is kept for diagnostics. It is fenced by
// lease_owner = owner and an open state. Parameters: ctx bounds the write and
// id/owner identify the session and lease holder. Returns:
// ErrLiveSessionLeaseLost (wrapped) when the fence matches no row, or another
// wrapped error.
func ReleaseLiveSessionLease(ctx context.Context, id, owner string) error {
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "release live session lease")
	}
	return guardedLiveSessionUpdate(ctx, "release live session lease",
		"id = ? AND lease_owner = ? AND state IN ?",
		[]any{id, owner, []string{LiveSessionCreating, LiveSessionActive}},
		map[string]any{"lease_until_ms": int64(0)})
}

// GetLiveSession reads one live session by gateway ID. Parameters: ctx bounds
// the read and id is the gateway session ID. Returns: the session, or a wrapped
// error (wrapping gorm.ErrRecordNotFound when absent).
func GetLiveSession(ctx context.Context, id string) (*LiveSession, error) {
	if DB == nil {
		return nil, errors.New("live session database unavailable")
	}
	if !liveSessionIDPattern.MatchString(id) {
		return nil, errors.New("get live session: invalid live session id")
	}
	var session LiveSession
	if err := DB.WithContext(ctx).Where("id = ?", id).Take(&session).Error; err != nil {
		return nil, errors.Wrapf(err, "get live session %s", id)
	}
	return &session, nil
}

// FindOwnedLiveSession reads the newest started session of a user by its provider
// ID. A refused creation never owns the ID it named. Parameters: ctx bounds the
// read, userID is the caller, surface the provider API the caller addresses and
// providerSessionID the ID the caller knows. Returns: the session, or a wrapped error
// (wrapping gorm.ErrRecordNotFound when the caller owns no such session).
func FindOwnedLiveSession(ctx context.Context, userID int, surface, providerSessionID string) (*LiveSession, error) {
	if DB == nil {
		return nil, errors.New("live session database unavailable")
	}
	if userID <= 0 || !liveProviderSessionIDPattern.MatchString(providerSessionID) {
		return nil, errors.Wrap(gorm.ErrRecordNotFound, "find live session: invalid provider session id")
	}
	var session LiveSession
	if err := DB.WithContext(ctx).
		Where("provider_session_id = ? AND user_id = ? AND COALESCE(surface, '') = ? AND state IN ?", providerSessionID, userID, surface,
			[]string{LiveSessionActive, LiveSessionSettled}).
		Order("created_at_ms DESC").Take(&session).Error; err != nil {
		return nil, errors.Wrap(err, "find live session")
	}
	return &session, nil
}

// guardedLiveSessionUpdate runs one fenced UPDATE on DB with SQLite busy
// retries. Parameters: ctx bounds the write, action names the operation for
// error context, guard/args form the parameterized WHERE fence and values are
// the columns to set. Returns: ErrLiveSessionLeaseLost (wrapped) when the fence
// matches no row, or another wrapped error.
func guardedLiveSessionUpdate(ctx context.Context, action, guard string, args []any, values map[string]any) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	err := runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		return applyGuardedLiveSessionUpdate(DB.WithContext(ctx), guard, args, values)
	})
	if err != nil {
		return errors.Wrap(err, action)
	}
	return nil
}

// applyGuardedLiveSessionUpdate applies values to the single row matched by
// guard on db (a handle or a transaction). MySQL reports changed rather than
// matched rows, so a zero count is confirmed with a COUNT over the same guard
// before being reported as a lost lease. Parameters: db is the handle, guard and
// args form the parameterized WHERE fence and values are the columns to set.
// Returns: ErrLiveSessionLeaseLost (with stack) when no row matches, or a
// wrapped database error.
func applyGuardedLiveSessionUpdate(db *gorm.DB, guard string, args []any, values map[string]any) error {
	result := db.Model(&LiveSession{}).Where(guard, args...).Updates(values)
	if result.Error != nil {
		return errors.Wrap(result.Error, "update live session")
	}
	if result.RowsAffected == 1 {
		return nil
	}
	if result.RowsAffected == 0 {
		var matched int64
		if err := db.Model(&LiveSession{}).Where(guard, args...).Count(&matched).Error; err != nil {
			return errors.Wrap(err, "confirm unchanged live session")
		}
		if matched == 1 {
			return nil
		}
	}
	return errors.WithStack(ErrLiveSessionLeaseLost)
}

// validateNewLiveSession checks a session before insertion. Parameters: s is the
// normalized session and nowMs the current UTC time in milliseconds. Returns: an
// error describing the first invalid field, or nil.
func validateNewLiveSession(s *LiveSession, nowMs int64) error {
	if !liveSessionIDPattern.MatchString(s.ID) {
		return errors.New("invalid live session id")
	}
	if err := validateLiveSessionOwner(s.LeaseOwner); err != nil {
		return err
	}
	if err := validateLiveSessionLeaseUntil(s.LeaseUntilMs, nowMs); err != nil {
		return err
	}
	if s.UserID <= 0 || s.TokenID <= 0 || s.ChannelID <= 0 || s.ChannelType < 0 || s.ProvisionalLogID < 0 {
		return errors.New("live session requires positive user, token and channel ids and non-negative channel type and log id")
	}
	if len(s.UserUUID) > 36 || len(s.TokenUUID) > 36 || len(s.ChannelUUID) > 36 {
		return errors.New("live session uuid snapshot exceeds 36 bytes")
	}
	if s.Model == "" || len(s.Model) > 128 || len(s.OriginModel) > 128 || len(s.BackendModel) > 256 {
		return errors.New("live session model names are empty or too long")
	}
	if s.ProviderSessionID != "" && !liveProviderSessionIDPattern.MatchString(s.ProviderSessionID) {
		return errors.New("invalid provider session id")
	}
	if s.Surface != "" && (s.Surface != LiveSurfaceRealtime || s.Transport == LiveTransportWebSocket) {
		return errors.New("live session surface does not fit its transport")
	}
	if s.BackendMaxOutput < 0 || s.StartedAtMs < 0 {
		return errors.New("live session backend limit and start time must be non-negative")
	}
	if math.IsNaN(s.GroupRatio) || math.IsInf(s.GroupRatio, 0) || s.GroupRatio < 0 {
		return errors.New("live session group ratio must be finite and non-negative")
	}
	for _, amount := range []int64{s.InitialQuota, s.ReservedQuota, s.CommittedQuota} {
		if err := validateLiveSessionQuota(amount); err != nil {
			return err
		}
	}
	if s.ReservedQuota < s.InitialQuota {
		return errors.New("live session reserved quota is below its initial quota")
	}
	if len(s.ChannelPricing) > MaxLiveSessionLedgerState {
		return errors.New("live session prices are too long")
	}
	return validateLiveSessionLedger(s.LedgerState)
}

// validateLiveSessionKey checks the session ID and lease owner used by fenced
// writes. Parameters: id is the gateway session ID and owner the lease holder.
// Returns: an error for a malformed value, or nil.
func validateLiveSessionKey(id, owner string) error {
	if !liveSessionIDPattern.MatchString(id) {
		return errors.New("invalid live session id")
	}
	return validateLiveSessionOwner(owner)
}

// validateLiveSessionOwner checks a lease owner. Parameters: owner is the lease
// holder identity. Returns: an error when it is empty or exceeds 64 bytes.
func validateLiveSessionOwner(owner string) error {
	if owner == "" || len(owner) > maxLiveSessionOwner {
		return errors.New("live session lease owner must be 1-64 bytes")
	}
	return nil
}

// validateLiveSessionLeaseUntil checks a lease end time. Parameters:
// leaseUntilMs is the proposed end and nowMs the current time, both UTC
// milliseconds. Returns: an error when it is not positive or ends more than
// MaxLiveSessionLeaseMs after now.
func validateLiveSessionLeaseUntil(leaseUntilMs, nowMs int64) error {
	if leaseUntilMs <= 0 || leaseUntilMs > nowMs+MaxLiveSessionLeaseMs {
		return errors.Errorf("live session lease end %d is outside (0, now+%dms]", leaseUntilMs, MaxLiveSessionLeaseMs)
	}
	return nil
}

// validateLiveSessionQuota checks a quota amount. Parameters: amount is the
// quota value. Returns: an error when it is negative or too large to sum safely.
func validateLiveSessionQuota(amount int64) error {
	if amount < 0 || amount > maxLiveSessionQuota {
		return errors.Errorf("live session quota %d is out of range", amount)
	}
	return nil
}

// validateLiveSessionLedger checks an exported ledger. Parameters: ledger is the
// ledger JSON. Returns: an error when it exceeds MaxLiveSessionLedgerState bytes
// or is non-empty invalid JSON.
func validateLiveSessionLedger(ledger string) error {
	if len(ledger) > MaxLiveSessionLedgerState {
		return errors.Errorf("live session ledger state of %d bytes exceeds %d", len(ledger), MaxLiveSessionLedgerState)
	}
	if ledger != "" && !json.Valid([]byte(ledger)) {
		return errors.New("live session ledger state is not valid JSON")
	}
	return nil
}

// clipLiveSessionSnapshot shortens a display-only snapshot to at most limit
// bytes without splitting a UTF-8 sequence. Parameters: value is the snapshot
// and limit the column size. Returns: the clipped value.
func clipLiveSessionSnapshot(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// DeleteFinishedLiveSessions removes settled and failed session rows whose
// consume log was delivered and that were last updated before beforeMs, at most
// limit rows per call, so the table stays bounded. Parameters: ctx bounds the delete, beforeMs is the UTC cutoff in
// milliseconds and limit caps the batch (1..1000). Returns: rows deleted.
func DeleteFinishedLiveSessions(ctx context.Context, beforeMs int64, limit int) (int64, error) {
	if beforeMs <= 0 {
		return 0, errors.New("live session retention cutoff must be positive")
	}
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	var ids []string
	if err := DB.WithContext(ctx).Model(&LiveSession{}).
		Where("state IN ? AND log_recorded = ? AND updated_at_ms < ?", []string{LiveSessionSettled, LiveSessionFailed}, true, beforeMs).
		Order("updated_at_ms ASC").Limit(limit).Pluck("id", &ids).Error; err != nil {
		return 0, errors.Wrap(err, "list finished live sessions")
	}
	if len(ids) == 0 {
		return 0, nil
	}
	result := DB.WithContext(ctx).Where("id IN ? AND state IN ?", ids, []string{LiveSessionSettled, LiveSessionFailed}).
		Delete(&LiveSession{})
	if result.Error != nil {
		return 0, errors.Wrap(result.Error, "delete finished live sessions")
	}
	return result.RowsAffected, nil
}
