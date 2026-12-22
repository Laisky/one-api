package model

import (
	"context"
	"encoding/json"
	"math"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/logger"
)

// SettleLiveSession closes an open session exactly once. ONE transaction moves
// the row to its terminal state, applies finalQuota minus the row's OWN
// reserved quota to the payer, and records user and channel usage. Because the
// terminal state and the money commit together, a crash or a concurrent monitor
// can neither skip nor repeat the adjustment: a second call finds no open row
// and changes nothing. An owner whose confirmation was lost repeats the same call
// and gets the same answer. Settlement may create debt, since the work was already
// performed. A deleted token or channel never blocks the owner's settlement and
// a reused numeric ID is never charged. Parameters: ctx bounds the write,
// id/owner identify the session and its lease holder, state is
// LiveSessionSettled or LiveSessionFailed (failed requires finalQuota 0 and
// refunds the hold), finalQuota the total charge, ledgerState the final ledger
// JSON and detail the consume-log projection. Returns: nil once this settlement
// is committed; ErrLiveSessionLeaseLost (wrapped) when the session is neither open
// under owner nor already settled by it with the same result; or another wrapped
// error after which the row is still open and will be recovered.
func SettleLiveSession(ctx context.Context, id, owner, state string, finalQuota int64, ledgerState string, detail ConsumeLogReconcileDetail) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "settle live session")
	}
	if err := validateLiveSessionQuota(finalQuota); err != nil {
		return errors.Wrap(err, "settle live session quota")
	}
	if state != LiveSessionSettled && (state != LiveSessionFailed || finalQuota != 0) {
		return errors.Errorf("settle live session: invalid terminal state %q for quota %d", state, finalQuota)
	}
	if err := validateLiveSessionLedger(ledgerState); err != nil {
		return errors.Wrap(err, "settle live session")
	}
	detail.FinalQuota = finalQuota
	receipt, err := json.Marshal(detail)
	if err != nil {
		return errors.Wrap(err, "encode live session consume log")
	}
	values := map[string]any{"state": state, "final_quota": finalQuota, "lease_until_ms": int64(0),
		"settlement_log": string(receipt), "log_recorded": false, "log_next_attempt_at_ms": int64(0), "log_failures": 0,
		"channel_pricing": ""}
	if ledgerState != "" {
		values["ledger_state"] = ledgerState
	}
	var payer Token
	repeated := false
	err = runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		repeated = false
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := applyGuardedLiveSessionUpdate(tx, "id = ? AND lease_owner = ? AND state IN ?",
				[]any{id, owner, []string{LiveSessionCreating, LiveSessionActive}}, values); err != nil {
				if !errors.Is(err, ErrLiveSessionLeaseLost) {
					return err
				}
				// The owner of a terminal row never changes, so this owner wrote it.
				var committed int64
				if countErr := tx.Model(&LiveSession{}).Where("id = ? AND lease_owner = ? AND state = ? AND final_quota = ?", id, owner, state, finalQuota).
					Count(&committed).Error; countErr != nil {
					return errors.Wrap(countErr, "look for a committed live session settlement")
				}
				if repeated = committed == 1; repeated {
					return nil
				}
				return err
			}
			var session LiveSession
			if err := tx.Where("id = ?", id).Take(&session).Error; err != nil {
				return errors.Wrap(err, "read settled live session")
			}
			token, err := settleLiveSessionWallet(tx, &session)
			payer = token
			return err
		}))
	})
	if err != nil {
		return errors.Wrap(err, "settle live session")
	}
	if repeated {
		// The caches of the payer still miss the write whose answer was lost.
		return refreshSettledLiveSessionPayer(ctx, id)
	}
	refreshLiveSessionPayerCaches(ctx, id, payer.UserId, payer.Key)
	return nil
}

// refreshSettledLiveSessionPayer refreshes the payer's caches for a settlement that an
// earlier attempt committed. Parameters: ctx bounds the reads and id is the session.
// Returns: a wrapped read error; repeating the settlement is harmless.
func refreshSettledLiveSessionPayer(ctx context.Context, id string) error {
	session, err := GetLiveSession(ctx, id)
	if err != nil {
		return err
	}
	var token Token
	if err := DB.WithContext(ctx).Where("id = ? AND user_id = ?", session.TokenID, session.UserID).Take(&token).Error; err != nil &&
		!errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.Wrap(err, "load the payer of a settled live session")
	}
	refreshLiveSessionPayerCaches(ctx, id, session.UserID, token.Key)
	return nil
}

// PlanLiveSessionRefund records on an open row that nothing ran at the provider, so the
// session must be closed as failed. It moves no money: SettleLiveSession does that, and
// recovery repeats it when this owner cannot. Parameters: ctx bounds the write, id/owner
// identify the session and its lease holder and detail is the consume-log projection of
// the refund. Returns: ErrLiveSessionLeaseLost (wrapped) when the session is not open
// under owner, or another wrapped error.
func PlanLiveSessionRefund(ctx context.Context, id, owner string, detail ConsumeLogReconcileDetail) error {
	if err := validateLiveSessionKey(id, owner); err != nil {
		return errors.Wrap(err, "plan live session refund")
	}
	plan, err := json.Marshal(detail)
	if err != nil {
		return errors.Wrap(err, "encode live session refund")
	}
	return guardedLiveSessionUpdate(ctx, "plan live session refund", "id = ? AND lease_owner = ? AND state IN ?",
		[]any{id, owner, []string{LiveSessionCreating, LiveSessionActive}}, map[string]any{"settlement_log": string(plan)})
}

// PlannedRefund returns the refund that PlanLiveSessionRefund recorded on an open row. It
// takes no parameters. Returns: its consume-log projection and whether there is one.
func (s *LiveSession) PlannedRefund() (ConsumeLogReconcileDetail, bool) {
	if s.SettlementLog == "" || (s.State != LiveSessionCreating && s.State != LiveSessionActive) {
		return ConsumeLogReconcileDetail{}, false
	}
	var detail ConsumeLogReconcileDetail
	if err := json.Unmarshal([]byte(s.SettlementLog), &detail); err != nil {
		// The marker itself says that nothing ran; only its text is lost.
		return ConsumeLogReconcileDetail{Content: "refunded: the session was not started"}, true
	}
	return detail, true
}

// settleLiveSessionWallet applies a terminal session's money inside tx.
// Parameters: tx is the enclosing transaction and session the persisted
// terminal row, the only authority for reserved and final quota. Returns: the
// payer token (without a key when it was deleted) or a wrapped error.
func settleLiveSessionWallet(tx *gorm.DB, session *LiveSession) (Token, error) {
	ownerQuery := tx.Where("id = ?", session.UserID)
	if session.UserUUID != "" {
		ownerQuery = ownerQuery.Where("uuid = ?", session.UserUUID)
	}
	if err := ownerQuery.Take(&User{}).Error; err != nil {
		return Token{}, errors.Wrap(err, "validate live session billing owner")
	}
	token := Token{}
	tokenQuery := tx.Where("id = ? AND user_id = ?", session.TokenID, session.UserID)
	if session.TokenUUID != "" {
		tokenQuery = tokenQuery.Where("uuid = ?", session.TokenUUID)
	}
	if err := tokenQuery.Take(&token).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return Token{}, errors.Wrap(err, "validate live session billing token")
		}
		// The token was deleted mid-session: the owner still pays, and no
		// replacement token with the same numeric ID is touched.
		token = Token{UserId: session.UserID, UnlimitedQuota: true}
	}
	if delta := session.FinalQuota - session.ReservedQuota; delta != 0 {
		if err := adjustSettledQuota(tx, &token, delta); err != nil {
			return Token{}, errors.Wrap(err, "adjust live session balance")
		}
	}
	if session.State != LiveSessionSettled {
		return token, nil
	}
	// A row written before a counter existed may hold NULL in it.
	result := tx.Model(&User{}).Where("id = ? AND COALESCE(used_quota, 0) <= ?", session.UserID, int64(math.MaxInt64)-session.FinalQuota).
		Updates(map[string]any{"used_quota": gorm.Expr("COALESCE(used_quota, 0) + ?", session.FinalQuota), "request_count": gorm.Expr("COALESCE(request_count, 0) + 1")})
	if result.Error != nil {
		return Token{}, errors.Wrap(result.Error, "record live session user usage")
	}
	if result.RowsAffected != 1 {
		return Token{}, errors.New("live session user usage overflow")
	}
	channel := tx.Model(&Channel{}).Where("id = ? AND COALESCE(used_quota, 0) <= ?", session.ChannelID, int64(math.MaxInt64)-session.FinalQuota)
	if session.ChannelUUID != "" {
		channel = channel.Where("uuid = ?", session.ChannelUUID)
	}
	if err := channel.Update("used_quota", gorm.Expr("COALESCE(used_quota, 0) + ?", session.FinalQuota)).Error; err != nil {
		return Token{}, errors.Wrap(err, "record live session channel usage")
	}
	return token, nil
}

// refreshLiveSessionPayerCaches invalidates the payer's cached token and
// reloads the cached user quota after a committed wallet write. Drift is logged
// at WARN and never fails the write. Parameters: ctx carries the logger, id
// names the session, userID the payer and tokenKey its key (may be empty).
// Returns: none.
func refreshLiveSessionPayerCaches(ctx context.Context, id string, userID int, tokenKey string) {
	if tokenKey != "" {
		clearTokenCache(ctx, tokenKey)
	}
	if err := CacheUpdateUserQuota(ctx, userID); err != nil {
		logger.FromContext(ctx).Warn("failed to refresh user quota cache after live session wallet write",
			zap.String("live_session_id", id), zap.Int("user_id", userID), zap.Error(err))
	}
}
