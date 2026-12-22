package model

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/common/logger"
)

// Live session lifecycle states. creating, active and settling are open states
// that a lease owner monitors; settled and failed are terminal.
const (
	LiveSessionCreating = "creating"
	LiveSessionActive   = "active"
	LiveSessionSettling = "settling"
	LiveSessionSettled  = "settled"
	LiveSessionFailed   = "failed"
)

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
// no row: another instance adopted the session, the lease expired, or the
// session is no longer in a state that permits the write.
var ErrLiveSessionLeaseLost = errors.New("live session lease is no longer owned")

var (
	liveSessionIDPattern         = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
	liveProviderSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// LiveSession is the durable record of one GPT-Live WebRTC session. The HTTP
// request that creates the session returns immediately; a detached monitor that
// holds the expiring lease extends the quota reservation, checkpoints the
// realtime ledger and settles billing. A crashed or restarted instance's
// sessions are adopted through ClaimExpiredLiveSessions. Credentials are never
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
	ChannelUUID       string  `gorm:"column:channel_uuid;size:36" json:"-"`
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
	StartedAtMs       int64   `gorm:"column:started_at_ms" json:"-"`
	InitialQuota      int64   `gorm:"column:initial_quota" json:"-"`
	ReservedQuota     int64   `gorm:"column:reserved_quota" json:"-"`
	CommittedQuota    int64   `gorm:"column:committed_quota" json:"-"`
	// FinalQuota is the frozen settlement plan while settling and the durable
	// wallet receipt once the row becomes terminal. Nil means not yet planned
	// (including rows written by the previous schema).
	FinalQuota *int64 `gorm:"column:final_quota" json:"-"`
	// Terminal wallet receipts retain an immutable, sanitized final-log projection
	// until LOG_DB acknowledges it. Existing rows default to no pending journal.
	FinalLogPayload  string `gorm:"column:final_log_payload;size:2097152" json:"-"`
	LogPending       bool   `gorm:"column:log_pending;not null;default:false;index:idx_live_sessions_log_due,priority:1" json:"-"`
	LogNextAttemptAt int64  `gorm:"column:log_next_attempt_at;not null;default:0;index:idx_live_sessions_log_due,priority:2" json:"-"`
	LogFailures      int    `gorm:"column:log_failures;not null;default:0" json:"-"`
	// A nullable due timestamp is a durable cache invalidation receipt. Legacy
	// terminal rows have no pending cache obligation; no token key is stored.
	CacheNextAttemptAt *int64 `gorm:"column:cache_next_attempt_at;index:idx_live_sessions_cache_due" json:"-"`

	// LedgerState uses a size above 64 KiB (like AsyncTask payloads) so GORM
	// emits MEDIUMTEXT on MySQL, varchar(2097152) on PostgreSQL and TEXT on
	// SQLite; a plain TEXT column holds only 64 KiB on MySQL.
	LedgerState  string `gorm:"column:ledger_state;size:2097152" json:"-"`
	State        string `gorm:"column:state;size:16;not null;index:idx_live_sessions_due,priority:1" json:"-"`
	LeaseOwner   string `gorm:"column:lease_owner;size:64" json:"-"`
	LeaseUntilMs int64  `gorm:"column:lease_until_ms;index:idx_live_sessions_due,priority:2" json:"-"`
	CreatedAtMs  int64  `gorm:"column:created_at_ms;autoCreateTime:milli" json:"-"`
	UpdatedAtMs  int64  `gorm:"column:updated_at_ms;autoUpdateTime:milli" json:"-"`
}

// TableName returns "live_sessions", the table that stores LiveSession rows.
func (LiveSession) TableName() string { return "live_sessions" }

// NewLiveSessionID returns a random opaque gateway live session ID ("ls_" plus a
// UUID); it is not the provider's session ID.
func NewLiveSessionID() string { return LiveSessionIDPrefix + uuid.NewString() }

// CreateLiveSession inserts s in state creating with the caller's LeaseOwner and
// LeaseUntilMs. An empty ID is replaced by NewLiveSessionID, and a zero
// ReservedQuota defaults to InitialQuota (the admission debit already taken by
// PreConsumeTokenQuota). Display-only snapshots (token name, username, request
// and trace IDs) are clipped to their column sizes; authoritative fields are
// validated. Parameters: ctx bounds the write and s is the session to persist,
// updated in place with its ID, state and timestamps. Returns: a wrapped error
// on invalid input or a failed insert.
func CreateLiveSession(ctx context.Context, s *LiveSession) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	if s == nil {
		return errors.New("live session is nil")
	}
	if s.ID == "" {
		s.ID = NewLiveSessionID()
	}
	if s.ReservedQuota == 0 {
		s.ReservedQuota = s.InitialQuota
	}
	s.TokenName = clipLiveSessionSnapshot(s.TokenName, 64)
	s.Username = clipLiveSessionSnapshot(s.Username, 64)
	s.RequestID = clipLiveSessionSnapshot(s.RequestID, 64)
	s.TraceID = clipLiveSessionSnapshot(s.TraceID, 64)
	now := time.Now().UTC().UnixMilli()
	if err := validateNewLiveSession(s, now); err != nil {
		return errors.Wrap(err, "validate new live session")
	}
	s.State = LiveSessionCreating
	s.FinalQuota = nil
	s.FinalLogPayload, s.LogPending, s.LogNextAttemptAt, s.LogFailures = "", false, 0, 0
	s.CacheNextAttemptAt = nil
	s.CreatedAtMs, s.UpdatedAtMs = now, now
	err := runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		return errors.WithStack(DB.WithContext(ctx).Create(s).Error)
	})
	if err != nil {
		return errors.Wrap(err, "insert live session")
	}
	return nil
}

// ActivateLiveSession records the provider session after the SDP exchange.
// The write is fenced by state creating and lease_owner = owner. Parameters:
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
		"id = ? AND state = ? AND lease_owner = ? AND lease_until_ms > ?", []any{id, LiveSessionCreating, owner, time.Now().UTC().UnixMilli()},
		map[string]any{"provider_session_id": providerSessionID, "video": video, "state": LiveSessionActive, "lease_until_ms": leaseUntilMs})
}

// CheckpointLiveSession renews the lease and stores the committed quota and the
// exported realtime ledger. It is fenced by state IN (active, settling),
// lease_owner = owner and an unexpired lease (lease_until_ms > now, UTC).
// Parameters: ctx bounds the write, id/owner identify the session and lease
// holder, committedQuota is the non-negative quota priced so far, ledgerState is
// the ledger JSON (empty or valid JSON, at most MaxLiveSessionLedgerState bytes)
// and leaseUntilMs is the renewed lease end. Returns: ErrLiveSessionLeaseLost
// (wrapped) when the fence matches no row, or another wrapped error.
func CheckpointLiveSession(ctx context.Context, id, owner string, committedQuota int64, ledgerState string, leaseUntilMs int64) error {
	nowMs := time.Now().UTC().UnixMilli()
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "checkpoint live session")
	}
	if err := validateLiveSessionQuota(committedQuota); err != nil {
		return errors.Wrap(err, "checkpoint live session committed quota")
	}
	if err := validateLiveSessionLedger(ledgerState); err != nil {
		return errors.Wrap(err, "checkpoint live session")
	}
	if err := validateLiveSessionLeaseUntil(leaseUntilMs, nowMs); err != nil {
		return errors.Wrap(err, "checkpoint live session")
	}
	return guardedLiveSessionUpdate(ctx, "checkpoint live session",
		"id = ? AND state IN ? AND lease_owner = ? AND lease_until_ms > ?",
		[]any{id, []string{LiveSessionActive, LiveSessionSettling}, owner, nowMs},
		map[string]any{"committed_quota": committedQuota, "ledger_state": ledgerState, "lease_until_ms": leaseUntilMs})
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
				"id = ? AND lease_owner = ? AND state IN ? AND token_id = ? AND user_id = ? AND lease_until_ms > ?",
				[]any{id, owner, []string{LiveSessionCreating, LiveSessionActive}, tokenID, userID, time.Now().UTC().UnixMilli()},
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
	if tokenKey != "" {
		clearTokenCache(ctx, tokenKey)
	}
	if cacheErr := CacheDecreaseUserQuota(ctx, userID, amount); cacheErr != nil {
		logger.FromContext(ctx).Warn("failed to sync user quota cache after live session reservation",
			zap.String("live_session_id", id), zap.Int("user_id", userID), zap.Int64("amount", amount), zap.Error(cacheErr))
	}
	return nil
}

// debitLiveSessionWallet debits amount from the token and its user inside tx
// with the same checks and classified errors as PreConsumeTokenQuota.
// Parameters: tx is the enclosing transaction, tokenID/userID identify the
// payer and amount is the positive debit. Returns: the token key for cache
// invalidation, or a wrapped error (errkind.Quota on insufficient balance).
func debitLiveSessionWallet(tx *gorm.DB, tokenID, userID int, amount int64) (string, error) {
	var token Token
	if err := tx.Where("id = ? AND user_id = ?", tokenID, userID).Take(&token).Error; err != nil {
		return "", identity.Tag(errors.Wrapf(err, "load live session token %d", tokenID), identity.NewTokenRef(tokenID, "", ""))
	}
	if !token.UnlimitedQuota && token.RemainQuota < amount {
		return "", errkind.Quota(identity.Tag(
			errors.Errorf("insufficient token quota: required=%d, available=%d, tokenId=%d", amount, token.RemainQuota, tokenID),
			token.Ref(), token.OwnerRef()))
	}
	var userQuota int64
	if err := tx.Model(&User{}).Select("quota").Where("id = ?", userID).Row().Scan(&userQuota); err != nil {
		return "", identity.Tag(errors.Wrapf(err, "load live session user quota %d", userID), token.Ref(), token.OwnerRef())
	}
	if userQuota < amount {
		return "", errkind.Quota(identity.Tag(
			errors.Errorf("insufficient user quota: required=%d, available=%d, userId=%d, tokenId=%d", amount, userQuota, userID, tokenID),
			token.Ref(), token.OwnerRef()))
	}
	if err := adjustPostConsumeQuota(tx, &token, amount); err != nil {
		return "", identity.Tag(errors.Wrap(err, "reserve live session quota"), token.Ref(), token.OwnerRef())
	}
	return token.Key, nil
}

// ClaimExpiredLiveSessions adopts open sessions whose lease has expired. It
// reads at most limit rows with state IN (creating, active, settling) and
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
		Where("state IN ? AND lease_until_ms <= ?", []string{LiveSessionCreating, LiveSessionActive, LiveSessionSettling}, nowMs).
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
				Updates(map[string]any{"lease_owner": owner, "lease_until_ms": leaseUntil})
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
		[]any{id, owner, []string{LiveSessionCreating, LiveSessionActive, LiveSessionSettling}},
		map[string]any{"lease_until_ms": int64(0)})
}

// MarkLiveSessionSettling moves an open session to settling and stores its
// final ledger and committed quota. It is fenced by lease_owner = owner and
// state IN (creating, active, settling), so repeating it is allowed. It does
// not renew the lease; call CheckpointLiveSession to keep a long settlement
// fenced against adoption. Parameters: ctx bounds the write, id/owner identify
// the session and lease holder, ledgerState is the final ledger JSON and
// committedQuota the non-negative final quota. Returns: ErrLiveSessionLeaseLost
// (wrapped) when the fence matches no row, or another wrapped error.
func MarkLiveSessionSettling(ctx context.Context, id, owner string, ledgerState string, committedQuota int64, finalQuota ...int64) error {
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "mark live session settling")
	}
	if err := validateLiveSessionQuota(committedQuota); err != nil {
		return errors.Wrap(err, "mark live session settling committed quota")
	}
	if err := validateLiveSessionLedger(ledgerState); err != nil {
		return errors.Wrap(err, "mark live session settling")
	}
	guard := "id = ? AND lease_owner = ? AND state IN ? AND lease_until_ms > ?"
	args := []any{id, owner, []string{LiveSessionCreating, LiveSessionActive, LiveSessionSettling}, time.Now().UTC().UnixMilli()}
	values := map[string]any{"state": LiveSessionSettling, "ledger_state": ledgerState, "committed_quota": committedQuota}
	if len(finalQuota) > 0 {
		if err := validateLiveSessionQuota(finalQuota[0]); err != nil {
			return errors.Wrap(err, "mark live session final quota")
		}
		guard += " AND (final_quota IS NULL OR final_quota = ?)"
		args = append(args, finalQuota[0])
		values["final_quota"] = finalQuota[0]
	}
	return guardedLiveSessionUpdate(ctx, "mark live session settling", guard, args, values)
}

// FinishLiveSession moves a session to a terminal state and clears its lease
// (lease_until_ms = 0; the owner is kept so a caller can confirm its own finish
// via GetLiveSession after an ambiguous commit). settled requires state
// settling; failed accepts creating (a failed creation) or settling. Parameters:
// ctx bounds the write, id/owner identify the session and lease holder and
// state is LiveSessionSettled or LiveSessionFailed. Returns:
// ErrLiveSessionLeaseLost (wrapped) when the fence matches no row, or another
// wrapped error.
func FinishLiveSession(ctx context.Context, id, owner, state string) error {
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "finish live session")
	}
	var from []string
	switch state {
	case LiveSessionSettled:
		from = []string{LiveSessionSettling}
	case LiveSessionFailed:
		from = []string{LiveSessionCreating, LiveSessionSettling}
	default:
		return errors.Errorf("finish live session: invalid terminal state %q", state)
	}
	return guardedLiveSessionUpdate(ctx, "finish live session",
		"id = ? AND lease_owner = ? AND state IN ?", []any{id, owner, from},
		map[string]any{"state": state, "lease_until_ms": int64(0)})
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

// DeleteFinishedLiveSessions removes settled and failed session rows last
// updated before beforeMs, at most limit rows per call, so the table stays
// bounded. Parameters: ctx bounds the delete, beforeMs is the UTC cutoff in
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
		Where("state IN ? AND updated_at_ms < ? AND log_pending = ? AND cache_next_attempt_at IS NULL", []string{LiveSessionSettled, LiveSessionFailed}, beforeMs, false).
		Order("updated_at_ms ASC").Limit(limit).Pluck("id", &ids).Error; err != nil {
		return 0, errors.Wrap(err, "list finished live sessions")
	}
	if len(ids) == 0 {
		return 0, nil
	}
	result := DB.WithContext(ctx).Where("id IN ? AND state IN ? AND log_pending = ? AND cache_next_attempt_at IS NULL", ids, []string{LiveSessionSettled, LiveSessionFailed}, false).
		Delete(&LiveSession{})
	if result.Error != nil {
		return 0, errors.Wrap(result.Error, "delete finished live sessions")
	}
	return result.RowsAffected, nil
}
