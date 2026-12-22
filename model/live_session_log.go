package model

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/helper"
)

// The existing LOG_DB financial receipt table provides an atomic, unique
// delivery fence across both async jobs and live sessions without another
// log-table column/index or a second receipt table.
// LiveSession.ID is validated against a 40-byte ASCII bound; the prefixed
// receipt is at most 53 bytes, below the existing 64-byte TaskID limit.
const liveLogReceiptPrefix = "live-session:"

func updateLiveSessionAggregates(tx *gorm.DB, row *LiveSession, total int64) error {
	user := tx.Model(&User{}).Where("id = ? AND COALESCE(used_quota, 0) <= ? AND COALESCE(request_count, 0) < ?", row.UserID, int64(math.MaxInt64)-total, int64(math.MaxInt32))
	if row.UserUUID != "" {
		user = user.Where("uuid = ?", row.UserUUID)
	}
	result := user.Updates(map[string]any{"used_quota": gorm.Expr("COALESCE(used_quota, 0) + ?", total), "request_count": gorm.Expr("COALESCE(request_count, 0) + 1")})
	if result.Error != nil {
		return errors.Wrap(result.Error, "increment live user usage")
	}
	if result.RowsAffected != 1 {
		return errors.New("live user usage is unavailable or overflows")
	}
	// A channel may have been deleted while the session was live. Keep billing
	// its original user; never increment a new channel reusing its identity.
	channel := func() *gorm.DB {
		q := tx.Model(&Channel{}).Where("id = ?", row.ChannelID)
		if row.ChannelUUID != "" {
			q = q.Where("uuid = ?", row.ChannelUUID)
		}
		return q
	}
	result = channel().Where("COALESCE(used_quota, 0) <= ?", int64(math.MaxInt64)-total).Update("used_quota", gorm.Expr("COALESCE(used_quota, 0) + ?", total))
	if result.Error != nil {
		return errors.Wrap(result.Error, "increment live channel usage")
	}
	if result.RowsAffected != 1 {
		var count int64
		if err := channel().Count(&count).Error; err != nil {
			return errors.Wrap(err, "check live channel usage identity")
		}
		if count > 0 {
			return errors.New("live channel usage overflows")
		}
	}
	return nil
}

// journalLiveSessionLog freezes the exact financial projection inside the
// wallet transaction. It never calls LOG_DB or caches while holding that lock.
func journalLiveSessionLog(tx *gorm.DB, row *LiveSession, total int64, state string, entry *Log) error {
	if row.ProvisionalLogID <= 0 && (!config.IsLogConsumeEnabled() || entry == nil) {
		return nil
	}
	var log Log
	if entry != nil {
		log = *entry
	} else {
		log = Log{UserId: row.UserID, UserUUID: StringPtrIfNotEmpty(row.UserUUID), ChannelId: row.ChannelID, ChannelUUID: StringPtrIfNotEmpty(row.ChannelUUID),
			TokenName: row.TokenName, TokenUUID: StringPtrIfNotEmpty(row.TokenUUID), ModelName: row.Model, OriginModelName: row.OriginModel,
			RequestId: row.RequestID, TraceId: row.TraceID, IsStream: true, Content: "refunded: live_session_refused"}
	}
	if log.UserId != row.UserID || log.ChannelId != row.ChannelID || clipLiveSessionSnapshot(log.RequestId, 64) != row.RequestID {
		return errors.New("live session final log identity differs from durable session")
	}
	log.Id = 0
	log.RequestId = row.RequestID
	log.TraceId = row.TraceID
	log.Type = LogTypeConsume
	log.Quota = int(total)
	log.CreatedAt = helper.GetTimestamp()
	log.Username = row.Username
	if log.Username == "" {
		var u User
		if err := tx.Select("username").Where("id = ?", row.UserID).Take(&u).Error; err != nil {
			return errors.Wrap(err, "load live settlement username")
		}
		log.Username = u.Username
	}
	log.Metadata = SanitizeLogMetadata(CloneLogMetadata(log.Metadata))
	delete(log.Metadata, LogMetadataKeyProvisional)
	if state == LiveSessionFailed && total == 0 {
		log.Content = "refunded: live_session_refused"
	}
	ensureLogContent(&log)
	projection := newLiveFinalLog(log)
	payload, err := json.Marshal(&projection)
	if err != nil {
		return errors.Wrap(err, "marshal live session final log")
	}
	if len(payload) > MaxLiveSessionLedgerState {
		return errors.New("live session final log payload too large")
	}
	result := tx.Model(&LiveSession{}).Where("id = ?", row.ID).Updates(map[string]any{
		"final_log_payload": string(payload), "log_pending": true, "log_next_attempt_at": int64(0), "log_failures": 0,
	})
	if result.Error != nil {
		return errors.Wrap(result.Error, "persist live session log journal")
	}
	if result.RowsAffected != 1 {
		return errors.New("missing live session log journal row")
	}
	return nil
}

// DeliverLiveSessionLog finishes an already committed wallet receipt. The
// LOG_DB receipt and log write are atomic, so interruption before the primary
// acknowledgement or a concurrent retry cannot create another log.
func DeliverLiveSessionLog(ctx context.Context, id string) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	var row LiveSession
	if err := DB.WithContext(ctx).Select("id", "state", "final_quota", "user_id", "channel_id", "request_id", "provisional_log_id", "final_log_payload", "log_pending").Where("id = ? AND state IN ?", id, []string{LiveSessionSettled, LiveSessionFailed}).Take(&row).Error; err != nil {
		return errors.Wrap(err, "read live session log journal")
	}
	if !row.LogPending {
		return nil
	}
	if LOG_DB == nil {
		return errors.New("live session log database unavailable")
	}
	var projection liveFinalLog
	decoder := json.NewDecoder(strings.NewReader(row.FinalLogPayload))
	decoder.UseNumber()
	if err := decoder.Decode(&projection); err != nil {
		return errors.Wrap(err, "restore live session final log")
	}
	entry := projection.log()
	if row.FinalQuota == nil || int64(entry.Quota) != *row.FinalQuota || entry.UserId != row.UserID || entry.ChannelId != row.ChannelID || entry.RequestId != row.RequestID {
		return errors.New("live session final log does not match committed wallet receipt")
	}
	if err := writeLiveSessionLog(ctx, &row, &entry); err != nil {
		return errors.Wrap(err, "deliver live financial log")
	}
	if err := DB.WithContext(ctx).Model(&LiveSession{}).Where("id = ? AND state IN ? AND log_pending = ?", id, []string{LiveSessionSettled, LiveSessionFailed}, true).
		Updates(map[string]any{"log_pending": false, "final_log_payload": "", "log_next_attempt_at": int64(0), "log_failures": 0}).Error; err != nil {
		return errors.Wrap(err, "acknowledge live session final log")
	}
	return nil
}

func writeLiveSessionLog(ctx context.Context, row *LiveSession, entry *Log) error {
	key := liveLogReceiptPrefix + row.ID
	db := LOG_DB
	err := runWithSQLiteBusyRetryForDB(ctx, db, func() error {
		return errors.WithStack(db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var receipt AsyncTaskLogReceipt
			err := tx.Where("task_id = ?", key).Take(&receipt).Error
			if err == nil {
				if receipt.Revision == 1 && receipt.LogID > 0 {
					return nil
				}
				return errors.New("invalid live session log receipt")
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return errors.Wrap(err, "read live session log receipt")
			}
			receipt = AsyncTaskLogReceipt{TaskID: key, Revision: 1}
			if err := tx.Create(&receipt).Error; err != nil {
				return errors.Wrap(err, "create live session log receipt")
			}
			logID := 0
			if row.ProvisionalLogID > 0 {
				var log Log
				err := tx.Where("id = ? AND user_id = ? AND channel_id = ?", row.ProvisionalLogID, row.UserID, row.ChannelID).Take(&log).Error
				if err == nil && clipLiveSessionSnapshot(log.RequestId, 64) == row.RequestID {
					if log.Type != LogTypeProvisional && log.Type != LogTypeConsume {
						return errors.New("live session provisional log has unexpected type")
					}
					updates := map[string]any{"type": LogTypeConsume, "quota": entry.Quota, "content": entry.Content, "prompt_tokens": entry.PromptTokens,
						"completion_tokens": entry.CompletionTokens, "cached_prompt_tokens": entry.CachedPromptTokens, "elapsed_time": entry.ElapsedTime, "metadata": entry.Metadata}
					if err := tx.Model(&log).Updates(updates).Error; err != nil {
						return errors.Wrap(err, "reconcile live session provisional log")
					}
					logID = log.Id
				} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return errors.Wrap(err, "find live session provisional log")
				}
			}
			if logID == 0 {
				fresh := *entry
				fresh.Id = 0
				if err := tx.Create(&fresh).Error; err != nil {
					return errors.Wrap(err, "write live session final log")
				}
				logID = fresh.Id
			}
			result := tx.Model(&AsyncTaskLogReceipt{}).Where("task_id = ?", key).Update("log_id", logID)
			if result.Error != nil {
				return errors.Wrap(result.Error, "link live session final log")
			}
			if result.RowsAffected != 1 {
				return errors.New("missing live session log delivery receipt")
			}
			return nil
		}))
	})
	if err != nil {
		var existing AsyncTaskLogReceipt
		if lookup := db.WithContext(ctx).Where("task_id = ?", key).Take(&existing).Error; lookup == nil && existing.Revision == 1 && existing.LogID > 0 {
			return nil
		}
		return errors.Wrap(err, "commit live session log receipt")
	}
	return nil
}

// FlushLiveSessionLogs retries bounded due terminal receipts independently of
// session adoption. A poisoned log has its own backoff and cannot occupy the
// first batch forever. Retention never removes a pending journal.
func FlushLiveSessionLogs(ctx context.Context) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	now := time.Now().UTC()
	var pending []LiveSession
	if err := DB.WithContext(ctx).Select("id", "log_failures").Where("state IN ? AND log_pending = ? AND log_next_attempt_at <= ?", []string{LiveSessionSettled, LiveSessionFailed}, true, now.UnixMilli()).
		Order("log_next_attempt_at ASC, updated_at_ms ASC").Limit(DefaultLiveSessionClaimLimit).Find(&pending).Error; err != nil {
		return errors.Wrap(err, "list due live financial logs")
	}
	var firstErr error
	for _, row := range pending {
		if err := DeliverLiveSessionLog(ctx, row.ID); err != nil {
			if firstErr == nil {
				firstErr = errors.Wrap(err, "deliver pending live session log")
			}
			failures := min(row.LogFailures+1, 8)
			next := now.Add(time.Duration(min(300, 1<<failures)) * time.Second).UnixMilli()
			if err := DB.WithContext(ctx).Model(&LiveSession{}).Where("id = ? AND log_pending = ?", row.ID, true).
				Updates(map[string]any{"log_failures": failures, "log_next_attempt_at": next}).Error; err != nil {
				firstErr = errors.Wrap(errors.Join(firstErr, err), "persist live session log backoff")
			}
		}
	}
	return firstErr
}
