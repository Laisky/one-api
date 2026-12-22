package model

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
)

const (
	// liveSessionLogBatch bounds one pass of the consume-log outbox.
	liveSessionLogBatch = 32
	// liveSessionCacheTimeout bounds the cache work of one pass, so that an unreachable
	// Redis cannot hold up the consume logs behind it.
	liveSessionCacheTimeout = 5 * time.Second
	// liveLogReceiptPrefix distinguishes the delivery receipts of live sessions from those
	// of other work in the log database. A session ID has at most 40 bytes, so a receipt
	// key fits its column.
	liveLogReceiptPrefix = "live-session:"
)

// FlushLiveSessionLogs projects settled sessions onto their consume-log rows and drops
// the payer's cached balances once more, because Redis may have been down or the process
// may have stopped right after the wallet commit. Each session is retried with
// independent exponential backoff. Repeating a delivery is harmless. Parameters: ctx
// bounds the pass. Returns: the first delivery error; failed rows stay queued.
func FlushLiveSessionLogs(ctx context.Context) error {
	if DB == nil || LOG_DB == nil {
		return errors.New("live session log databases unavailable")
	}
	now := time.Now().UTC()
	var sessions []LiveSession
	if err := DB.WithContext(ctx).
		Where("log_recorded = ? AND state IN ? AND log_next_attempt_at_ms <= ?", false,
			[]string{LiveSessionSettled, LiveSessionFailed}, now.UnixMilli()).
		Order("log_next_attempt_at_ms ASC").Limit(liveSessionLogBatch).Find(&sessions).Error; err != nil {
		return errors.Wrap(err, "load live session log outbox")
	}
	cacheCtx, cancel := context.WithTimeout(ctx, liveSessionCacheTimeout)
	defer cancel()
	var firstErr error
	for i := range sessions {
		session := &sessions[i]
		err := deliverLiveSessionLog(ctx, session)
		if cacheErr := dropLiveSessionPayerCaches(cacheCtx, session); cacheErr != nil {
			err = errors.Join(err, cacheErr)
		}
		values := map[string]any{"log_recorded": true, "log_failures": 0}
		if err != nil {
			if firstErr == nil {
				firstErr = errors.Wrapf(err, "deliver live session log %s", session.ID)
			}
			failures := min(session.LogFailures+1, 8)
			values = map[string]any{"log_failures": failures,
				"log_next_attempt_at_ms": now.Add(time.Duration(min(300, 1<<failures)) * time.Second).UnixMilli()}
		}
		if writeErr := DB.WithContext(ctx).Model(&LiveSession{}).Where("id = ?", session.ID).Updates(values).Error; writeErr != nil && firstErr == nil {
			firstErr = errors.Wrap(writeErr, "persist live session log delivery")
		}
	}
	return firstErr
}

// dropLiveSessionPayerCaches deletes the cached balances of a finished session's payer, so
// that the next request reads the committed ones. It deletes instead of writing, because a
// late write could replace a newer balance. A replaced token with the same numeric ID keeps
// its cache entry. Parameters: ctx bounds the work and session is the terminal row. Returns:
// a wrapped error when an entry may still be there.
func dropLiveSessionPayerCaches(ctx context.Context, session *LiveSession) error {
	if !common.IsRedisEnabled() {
		return nil
	}
	keys := []string{fmt.Sprintf("user_quota:%d", session.UserID), fmt.Sprintf("user_obj:%d", session.UserID)}
	query := DB.WithContext(ctx).Where("id = ? AND user_id = ?", session.TokenID, session.UserID)
	if session.TokenUUID != "" {
		query = query.Where("uuid = ?", session.TokenUUID)
	}
	var token Token
	if err := query.Take(&token).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.Wrap(err, "load the token of a finished live session")
	}
	if token.Key != "" {
		keys = append(keys, "token:"+token.Key)
	}
	for _, key := range keys {
		if err := common.RedisDel(ctx, key); err != nil {
			return errors.Wrap(err, "drop the cached balances of a finished live session")
		}
	}
	return nil
}

// deliverLiveSessionLog writes the consume log of a finished session. It rewrites the
// session's own provisional row. A charged session without one, because the log database
// failed when the session started or lost the row, gets a new row exactly once.
// Parameters: ctx bounds the writes and session is the terminal row. Returns: nil when
// the log is stored or none is wanted, or a wrapped error.
func deliverLiveSessionLog(ctx context.Context, session *LiveSession) error {
	var detail ConsumeLogReconcileDetail
	decoder := json.NewDecoder(strings.NewReader(session.SettlementLog))
	decoder.UseNumber()
	if err := decoder.Decode(&detail); err != nil {
		return errors.Wrap(err, "decode live session consume log")
	}
	if session.ProvisionalLogID > 0 {
		var count int64
		if err := LOG_DB.WithContext(ctx).Model(&Log{}).Where("id = ? AND user_id = ?", session.ProvisionalLogID, session.UserID).
			Count(&count).Error; err != nil {
			return errors.Wrap(err, "look for the provisional live session log")
		}
		if count == 1 {
			return errors.Wrap(ReconcileConsumeLogDetailed(ctx, session.ProvisionalLogID, detail), "reconcile the provisional live session log")
		}
	}
	if session.State != LiveSessionSettled || !config.IsLogConsumeEnabled() {
		return nil
	}
	return createLiveSessionLog(ctx, session, detail)
}

// createLiveSessionLog adds the consume log of a settled session. The row and a receipt
// that names the session are written in one transaction of the log database, so a repeat
// after a lost confirmation or by another instance finds the receipt and adds nothing.
// Parameters: ctx bounds the writes, session is the settled row and detail its consume-log
// projection. Returns: a wrapped error when the log is not known to be stored.
func createLiveSessionLog(ctx context.Context, session *LiveSession, detail ConsumeLogReconcileDetail) error {
	delete(detail.Metadata, LogMetadataKeyProvisional)
	entry := Log{Type: LogTypeConsume, CreatedAt: session.StartedAtMs / 1000, IsStream: true,
		UserId: session.UserID, UserUUID: StringPtrIfNotEmpty(session.UserUUID), Username: session.Username,
		TokenName: session.TokenName, TokenUUID: StringPtrIfNotEmpty(session.TokenUUID),
		ChannelId: session.ChannelID, ChannelUUID: StringPtrIfNotEmpty(session.ChannelUUID),
		ModelName: session.Model, OriginModelName: session.OriginModel, RequestId: session.RequestID, TraceId: session.TraceID,
		Quota: int(session.FinalQuota), Content: detail.Content, PromptTokens: detail.PromptTokens, CompletionTokens: detail.CompletionTokens,
		CachedPromptTokens: detail.CachedPromptTokens, ElapsedTime: detail.ElapsedTime, Metadata: detail.Metadata}
	if entry.Username == "" {
		entry.Username = GetUsernameById(session.UserID)
	}
	ensureLogContent(&entry)
	receipt := AsyncTaskLogReceipt{TaskID: liveLogReceiptPrefix + session.ID, Revision: 1}
	delivered := func() (bool, error) {
		var count int64
		err := LOG_DB.WithContext(ctx).Model(&AsyncTaskLogReceipt{}).Where("task_id = ?", receipt.TaskID).Count(&count).Error
		return count > 0, errors.Wrap(err, "read live session log receipt")
	}
	if done, err := delivered(); err != nil || done {
		return err
	}
	err := runWithSQLiteBusyRetryForDB(ctx, LOG_DB, func() error {
		row, proof := entry, receipt
		return errors.WithStack(LOG_DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&row).Error; err != nil {
				return errors.Wrap(err, "write live session consume log")
			}
			proof.LogID = row.Id
			return errors.Wrap(tx.Create(&proof).Error, "write live session log receipt")
		}))
	})
	if err == nil {
		return nil
	}
	// A lost confirmation and a faster instance both leave the receipt behind.
	if done, lookupErr := delivered(); lookupErr == nil && done {
		return nil
	}
	return errors.Wrap(err, "create live session consume log")
}
