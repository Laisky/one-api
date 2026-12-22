package model

import (
	"context"
	"math"
	"time"

	"github.com/Laisky/errors/v2"
	"gorm.io/gorm"

	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/logger"
)

// SettleConsumedTokenQuota durably applies the remaining charge for work already
// performed. Unlike admission, settlement can record debt when concurrent work
// exhausted a balance. Future admission still rejects insufficient funds. Both
// user and finite-token balances change in one transaction, never an in-memory
// batch; missing rows or arithmetic overflow return a wrapped error and roll back.
func SettleConsumedTokenQuota(ctx context.Context, tokenID int, userID int, quota int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if tokenID <= 0 || userID <= 0 || quota == math.MinInt64 {
		return errors.New("invalid consumed quota settlement")
	}
	token, err := GetTokenById(tokenID)
	if err != nil {
		return errors.Wrap(err, "load token for consumed quota settlement")
	}
	if token.UserId != userID {
		return errors.New("settlement token does not belong to the billed user")
	}
	if quota == 0 {
		return nil
	}
	if err := runWithSQLiteBusyRetry(ctx, func() error {
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return adjustSettledQuota(tx, token, quota)
		}))
	}); err != nil {
		return errors.Wrap(err, "commit consumed quota settlement")
	}
	clearTokenCache(ctx, token.Key)
	return nil
}

// adjustSettledQuota applies a signed debit inside tx with representability
// guards. It permits debt, but never a partial write or integer wraparound.
func adjustSettledQuota(tx *gorm.DB, token *Token, quota int64) error {
	user := tx.Model(&User{}).Where("id = ?", token.UserId)
	if quota > 0 {
		user = user.Where("quota >= ?", int64(math.MinInt64)+quota)
	} else {
		user = user.Where("quota <= ?", int64(math.MaxInt64)+quota)
	}
	result := user.Update("quota", gorm.Expr("quota - ?", quota))
	if result.Error != nil {
		return errors.Wrap(result.Error, "settle user balance")
	}
	if result.RowsAffected != 1 {
		return errors.New("missing user or user balance overflow in settlement")
	}
	if token.UnlimitedQuota {
		return nil
	}
	query := tx.Model(&Token{}).Where("id = ? AND user_id = ?", token.Id, token.UserId)
	if quota > 0 {
		query = query.Where("remain_quota >= ? AND used_quota <= ?", int64(math.MinInt64)+quota, int64(math.MaxInt64)-quota)
	} else {
		query = query.Where("remain_quota <= ? AND used_quota >= ?", int64(math.MaxInt64)+quota, int64(math.MinInt64)-quota)
	}
	result = query.Updates(map[string]any{"remain_quota": gorm.Expr("remain_quota - ?", quota),
		"used_quota": gorm.Expr("used_quota + ?", quota), "accessed_time": helper.GetTimestamp()})
	if result.Error != nil {
		return errors.Wrap(result.Error, "settle token balance")
	}
	if result.RowsAffected != 1 {
		return errors.New("missing token or token balance overflow in settlement")
	}
	return nil
}

// SettleLiveSessionQuota atomically commits the frozen session receipt, signed
// wallet adjustment and terminal state under the active lease. The session row
// is locked first, so adoption cannot overtake the transaction. An exact replay
// of a committed receipt returns false without charging or refunding twice.
// Cache invalidation occurs only after commit and does not affect its outcome.
func SettleLiveSessionQuota(ctx context.Context, id, owner string, tokenID, userID int, totalQuota int64, terminalState string, finalLog ...*Log) (bool, error) {
	if DB == nil {
		return false, errors.New("live session database unavailable")
	}
	if err := validateLiveSessionKey(id, owner); err != nil {
		return false, errors.Wrap(err, "settle live session")
	}
	if err := validateLiveSessionQuota(totalQuota); err != nil {
		return false, errors.Wrap(err, "settle live session total quota")
	}
	if tokenID <= 0 || userID <= 0 || (terminalState != LiveSessionSettled && terminalState != LiveSessionFailed) {
		return false, errors.New("invalid live session settlement")
	}
	var legacyTokenKey string
	var applied bool
	err := runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		applied = false
		legacyTokenKey = ""
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// Acquire the session-row write lock before touching any wallet row.
			result := tx.Model(&LiveSession{}).Where("id = ? AND state = ? AND lease_owner = ? AND lease_until_ms > ? AND token_id = ? AND user_id = ? AND final_quota = ?", id, LiveSessionSettling, owner, time.Now().UTC().UnixMilli(), tokenID, userID, totalQuota).Updates(map[string]any{"state": terminalState, "lease_until_ms": int64(0)})
			if result.Error != nil {
				return errors.Wrap(result.Error, "commit live session receipt")
			}
			if result.RowsAffected != 1 {
				var count int64
				if err := tx.Model(&LiveSession{}).Where("id = ? AND state = ? AND lease_owner = ? AND token_id = ? AND user_id = ? AND final_quota = ?", id, terminalState, owner, tokenID, userID, totalQuota).Count(&count).Error; err != nil {
					return errors.Wrap(err, "read committed live session receipt")
				}
				if count == 1 {
					return nil
				}
				return errors.WithStack(ErrLiveSessionLeaseLost)
			}
			var row LiveSession
			if err := tx.Select("id", "reserved_quota", "user_id", "user_uuid", "username", "channel_id", "channel_uuid", "token_name", "token_uuid", "model", "origin_model", "request_id", "trace_id", "provisional_log_id").Where("id = ?", id).Take(&row).Error; err != nil {
				return errors.Wrap(err, "load live session reservation")
			}
			if err := validateLiveSessionQuota(row.ReservedQuota); err != nil {
				return errors.Wrap(err, "validate live session reservation")
			}
			var token Token
			if err := tx.Where("id = ? AND user_id = ?", tokenID, userID).Take(&token).Error; err != nil {
				return errors.Wrap(err, "load live session settlement token")
			}
			delta := totalQuota - row.ReservedQuota
			if delta != 0 {
				if err := adjustSettledQuota(tx, &token, delta); err != nil {
					return errors.Wrap(err, "settle live session wallet")
				}
				if row.TokenUUID == "" && token.UUID == "" {
					legacyTokenKey = token.Key
				}
			}
			// A terminal receipt also records whether shared quota caches need
			// invalidation, independently of the optional consume log. The
			// immutable UUID makes a later token lookup safe without storing
			// the API key in this journal.
			if common.IsRedisEnabled() {
				fields := map[string]any{"cache_next_attempt_at": int64(0)}
				if row.TokenUUID == "" && token.UUID != "" {
					fields["token_uuid"] = token.UUID
				}
				if err := tx.Model(&LiveSession{}).Where("id = ?", id).Updates(fields).Error; err != nil {
					return errors.Wrap(err, "journal live session cache invalidation")
				}
			}
			// Main-database aggregates are part of the same fenced financial
			// transaction, not an asynchronous best-effort side effect.
			if totalQuota > 0 {
				if err := updateLiveSessionAggregates(tx, &row, totalQuota); err != nil {
					return errors.Wrap(err, "settle live session usage aggregates")
				}
			}
			var entry *Log
			if len(finalLog) > 0 {
				entry = finalLog[0]
			}
			if err := journalLiveSessionLog(tx, &row, totalQuota, terminalState, entry); err != nil {
				return errors.Wrap(err, "journal live session final log")
			}
			applied = true
			return nil
		}))
	})
	if err != nil {
		return false, errors.Wrap(err, "commit live session settlement")
	}
	if applied && legacyTokenKey != "" {
		// Preserve immediate invalidation for a pre-UUID token; no safe exact
		// identity exists for that key in durable recovery.
		clearTokenCache(ctx, legacyTokenKey)
	}
	if common.IsRedisEnabled() {
		cacheCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveCacheTimeout)
		defer cancel()
		if err := DeliverLiveSessionCache(cacheCtx, id); err != nil {
			logger.FromContext(cacheCtx).Warn("live session cache invalidation remains pending for recovery", zap.Error(err))
		}
	}
	return applied, nil
}
