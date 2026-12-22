package model

import (
	"context"
	"fmt"
	"time"

	"github.com/Laisky/errors/v2"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
)

const (
	liveCacheTimeout    = 5 * time.Second
	liveCacheRetryDelay = 15 * time.Second
)

// DeliverLiveSessionCache invalidates cache entries for an already committed
// receipt. Deletion is idempotent and avoids overwriting a newer balance with
// a snapshot from an earlier settlement. No token credential is persisted.
func DeliverLiveSessionCache(ctx context.Context, id string) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	if !common.IsRedisEnabled() {
		return nil
	}
	var row LiveSession
	if err := DB.WithContext(ctx).Select("id", "user_id", "token_id", "token_uuid", "cache_next_attempt_at").Where("id = ? AND state IN ?", id, []string{LiveSessionSettled, LiveSessionFailed}).Take(&row).Error; err != nil {
		return errors.Wrap(err, "read live session cache journal")
	}
	if row.CacheNextAttemptAt == nil {
		return nil
	}
	// A deleted or replaced token cannot authorize us to invalidate a new
	// token's cache. An absent legacy UUID cannot establish identity either.
	var token Token
	if row.TokenUUID != "" {
		err := DB.WithContext(ctx).Select("key").Where("id = ? AND user_id = ? AND uuid = ?", row.TokenID, row.UserID, row.TokenUUID).Take(&token).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.Wrap(err, "load live settlement token cache identity")
		}
	}
	if err := common.RedisDel(ctx, fmt.Sprintf("user_quota:%d", row.UserID)); err != nil {
		return errors.Wrap(err, "invalidate live session user quota")
	}
	if err := common.RedisDel(ctx, fmt.Sprintf("user_obj:%d", row.UserID)); err != nil {
		return errors.Wrap(err, "invalidate live session user object")
	}
	if token.Key != "" {
		if err := common.RedisDel(ctx, "token:"+token.Key); err != nil {
			return errors.Wrap(err, "invalidate live session token quota")
		}
	}
	if err := DB.WithContext(ctx).Model(&LiveSession{}).Where("id = ? AND cache_next_attempt_at IS NOT NULL", id).Update("cache_next_attempt_at", nil).Error; err != nil {
		return errors.Wrap(err, "acknowledge live session cache invalidation")
	}
	return nil
}

// FlushLiveSessionCaches retries a bounded terminal batch separately from
// log delivery. A transient Redis outage must not consume the entire worker
// interval or allow one poisoned row to occupy every batch.
func FlushLiveSessionCaches(ctx context.Context) error {
	if DB == nil {
		return errors.New("live session database unavailable")
	}
	if !common.IsRedisEnabled() {
		return nil
	}
	now := time.Now().UTC()
	var ids []string
	if err := DB.WithContext(ctx).Model(&LiveSession{}).Where("state IN ? AND cache_next_attempt_at <= ?", []string{LiveSessionSettled, LiveSessionFailed}, now.UnixMilli()).Order("cache_next_attempt_at ASC, id ASC").Limit(DefaultLiveSessionClaimLimit).Pluck("id", &ids).Error; err != nil {
		return errors.Wrap(err, "list due live session cache invalidations")
	}
	cacheCtx, cancel := context.WithTimeout(ctx, liveCacheTimeout)
	defer cancel()
	var firstErr error
	for _, id := range ids {
		if cacheCtx.Err() != nil {
			break
		}
		if err := DeliverLiveSessionCache(cacheCtx, id); err != nil {
			if firstErr == nil {
				firstErr = errors.Wrap(err, "deliver pending live session cache invalidation")
			}
			if err := DB.WithContext(ctx).Model(&LiveSession{}).Where("id = ? AND cache_next_attempt_at IS NOT NULL", id).Update("cache_next_attempt_at", now.Add(liveCacheRetryDelay).UnixMilli()).Error; err != nil {
				firstErr = errors.Wrap(errors.Join(firstErr, err), "persist live cache retry")
			}
		}
	}
	return firstErr
}
