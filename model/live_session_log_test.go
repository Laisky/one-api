package model

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
)

// separateLogStore gives a test its own log database and enables consume logs.
// Parameters: t owns cleanup and enabled is the setting. Returns: none.
func separateLogStore(t *testing.T, enabled bool) {
	t.Helper()
	previous, previousEnabled := LOG_DB, config.IsLogConsumeEnabled()
	logs, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "split_log.db")+"?_busy_timeout=5000"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, logs.AutoMigrate(&Log{}, &AsyncTaskLogReceipt{}))
	LOG_DB = logs
	config.SetLogConsumeEnabled(enabled)
	t.Cleanup(func() {
		LOG_DB = previous
		config.SetLogConsumeEnabled(previousEnabled)
		sqlDB, err := logs.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	})
}

// retryLiveLogs makes every queued consume log due and delivers it.
func retryLiveLogs(t *testing.T) error {
	t.Helper()
	require.NoError(t, DB.Model(&LiveSession{}).Where("1 = 1").UpdateColumn("log_next_attempt_at_ms", 0).Error)
	return FlushLiveSessionLogs(context.Background())
}

// TestLiveSessionFinalLogAckLossAndRetention checks a consume log that was stored while the
// main database could not record that. The session stays queued and is not pruned, the
// delivery receipt is kept with it, and neither a repeated delivery nor a repeated
// settlement writes a second log or moves money again.
func TestLiveSessionFinalLogAckLossAndRetention(t *testing.T) {
	wallet := liveSessionTestStore(t)
	separateLogStore(t, true)
	ctx := context.Background()
	row := newLiveSessionFixture(wallet, "ack-loss", time.Now().UTC().Add(time.Minute).UnixMilli())
	row.ID = strings.Repeat("a", 40)
	require.LessOrEqual(t, len(liveLogReceiptPrefix+row.ID), 64)
	require.NoError(t, ReserveLiveSession(ctx, row))
	settle := func() error {
		return SettleLiveSession(ctx, row.ID, row.LeaseOwner, LiveSessionSettled, 1500, `{}`, ConsumeLogReconcileDetail{Content: "synthetic completed bill"})
	}
	require.NoError(t, DB.Exec(`CREATE TRIGGER fail_live_log_ack BEFORE UPDATE OF log_recorded ON live_sessions WHEN NEW.log_recorded=1 BEGIN SELECT RAISE(ABORT,'injected acknowledgement failure'); END`).Error)
	require.NoError(t, settle())
	require.ErrorContains(t, FlushLiveSessionLogs(ctx), "injected acknowledgement failure")
	var receipt AsyncTaskLogReceipt
	require.NoError(t, LOG_DB.Where("task_id = ?", liveLogReceiptPrefix+row.ID).Take(&receipt).Error)
	require.Positive(t, receipt.LogID)
	stored, err := GetLiveSession(ctx, row.ID)
	require.NoError(t, err)
	require.False(t, stored.LogRecorded)
	deleted, err := DeleteFinishedLiveSessions(ctx, time.Now().Add(time.Hour).UnixMilli(), 100)
	require.NoError(t, err)
	require.Zero(t, deleted, "a queued log keeps its session")
	age := func() {
		require.NoError(t, LOG_DB.Model(&AsyncTaskLogReceipt{}).Where("1 = 1").
			UpdateColumns(map[string]any{"created_at": time.Now().Add(-40 * 24 * time.Hour).UnixMilli(), "next_check_at": 0}).Error)
		require.NoError(t, CleanAsyncTaskLogReceipts(ctx, time.Now()))
	}
	age()
	require.NoError(t, LOG_DB.Where("task_id = ?", receipt.TaskID).Take(&receipt).Error, "the receipt lives as long as its session")

	require.NoError(t, DB.Exec("DROP TRIGGER fail_live_log_ack").Error)
	require.NoError(t, settle(), "a repeated settlement leaves the log queued")
	require.NoError(t, retryLiveLogs(t))
	require.NoError(t, retryLiveLogs(t))
	stored, err = GetLiveSession(ctx, row.ID)
	require.NoError(t, err)
	require.True(t, stored.LogRecorded)
	var logs []Log
	require.NoError(t, LOG_DB.Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, receipt.LogID, logs[0].Id)
	require.Equal(t, 1500, logs[0].Quota)
	require.Equal(t, "synthetic completed bill", logs[0].Content)
	require.Equal(t, wallet.user.Username, logs[0].Username)
	var user User
	require.NoError(t, DB.First(&user, row.UserID).Error)
	require.EqualValues(t, 1500, user.UsedQuota)
	require.Equal(t, 1, user.RequestCount)

	deleted, err = DeleteFinishedLiveSessions(ctx, time.Now().Add(time.Hour).UnixMilli(), 100)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	age()
	var receipts int64
	require.NoError(t, LOG_DB.Model(&AsyncTaskLogReceipt{}).Count(&receipts).Error)
	require.Zero(t, receipts)
}

// TestLiveSessionFinalLogPolicy checks which finished sessions get a consume log, and that
// the usage counters follow the payer and never a channel that reuses a numeric ID.
func TestLiveSessionFinalLogPolicy(t *testing.T) {
	for _, tc := range []struct {
		name                                          string
		enabled, refused, provisional, lost, reusedID bool
		wantLogs                                      int64
	}{
		{name: "logging off"},
		{name: "refused without a provisional log", enabled: true, refused: true},
		{name: "refused with a provisional log and logging off", refused: true, provisional: true, wantLogs: 1},
		{name: "charged with a provisional log", enabled: true, provisional: true, wantLogs: 1},
		{name: "charged without a provisional log", enabled: true, wantLogs: 1},
		{name: "charged with a lost provisional log", enabled: true, provisional: true, lost: true, wantLogs: 1},
		{name: "reused channel ID", enabled: true, reusedID: true, wantLogs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wallet := liveSessionTestStore(t)
			separateLogStore(t, tc.enabled)
			ctx := context.Background()
			row := newLiveSessionFixture(wallet, "policy", time.Now().UTC().Add(time.Minute).UnixMilli())
			channel := &Channel{Id: row.ChannelID, UUID: row.ChannelUUID, Name: "live-test-channel"}
			if tc.reusedID {
				channel.UUID = "018f0000-0000-7000-8000-00000000dead"
			}
			require.NoError(t, DB.Create(channel).Error)
			if tc.provisional {
				log := Log{Type: LogTypeProvisional, UserId: row.UserID, ChannelId: row.ChannelID, RequestId: row.RequestID, Quota: 1000}
				require.NoError(t, LOG_DB.Create(&log).Error)
				row.ProvisionalLogID = log.Id
				if tc.lost {
					require.NoError(t, LOG_DB.Delete(&log).Error)
				}
			}
			require.NoError(t, ReserveLiveSession(ctx, row))
			state, total := LiveSessionSettled, int64(1500)
			if tc.refused {
				state, total = LiveSessionFailed, 0
			}
			require.NoError(t, SettleLiveSession(ctx, row.ID, row.LeaseOwner, state, total, `{}`, ConsumeLogReconcileDetail{Content: "synthetic bill"}))
			var passes sync.WaitGroup
			for range 4 {
				passes.Go(func() { _ = FlushLiveSessionLogs(ctx) })
			}
			passes.Wait()
			require.NoError(t, retryLiveLogs(t))
			var logs []Log
			require.NoError(t, LOG_DB.Find(&logs).Error)
			require.EqualValues(t, tc.wantLogs, len(logs))
			for _, log := range logs {
				require.Equal(t, LogTypeConsume, log.Type)
				require.EqualValues(t, total, log.Quota)
				require.Equal(t, row.RequestID, log.RequestId)
			}
			stored, err := GetLiveSession(ctx, row.ID)
			require.NoError(t, err)
			require.True(t, stored.LogRecorded)
			var user User
			require.NoError(t, DB.First(&user, row.UserID).Error)
			require.Equal(t, total, user.UsedQuota)
			require.Equal(t, min(total, 1), int64(user.RequestCount))
			require.NoError(t, DB.First(channel, row.ChannelID).Error)
			if tc.reusedID {
				total = 0
			}
			require.Equal(t, total, channel.UsedQuota)
		})
	}
}

// TestLiveSessionSettlementCountsFromNull checks that usage counters without a value, as a
// row from before they existed may have them, neither block a settlement nor stay empty.
func TestLiveSessionSettlementCountsFromNull(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	row := newLiveSessionFixture(wallet, "null", time.Now().UTC().Add(time.Minute).UnixMilli())
	require.NoError(t, DB.Create(&Channel{Id: row.ChannelID, UUID: row.ChannelUUID, Name: "live-test-channel"}).Error)
	require.NoError(t, DB.Exec("UPDATE users SET used_quota = NULL, request_count = NULL").Error)
	require.NoError(t, DB.Exec("UPDATE channels SET used_quota = NULL").Error)
	require.NoError(t, ReserveLiveSession(ctx, row))
	require.NoError(t, SettleLiveSession(ctx, row.ID, row.LeaseOwner, LiveSessionSettled, 1500, `{}`, ConsumeLogReconcileDetail{Content: "live"}))
	var used, requests, channel int64
	require.NoError(t, DB.Raw("SELECT used_quota, request_count FROM users WHERE id = ?", row.UserID).Row().Scan(&used, &requests))
	require.NoError(t, DB.Raw("SELECT used_quota FROM channels WHERE id = ?", row.ChannelID).Row().Scan(&channel))
	require.Equal(t, []int64{1500, 1, 1500}, []int64{used, requests, channel})
}

// TestLiveSessionCachesRecoverAfterOutage settles sessions while Redis fails, as when the
// process stops right after the wallet commit. The next outbox pass must make the committed
// balance visible at once, with consume logs switched on or off, must keep the session until
// then, and must not touch the wallet or the cache entry of a token that took over the ID.
func TestLiveSessionCachesRecoverAfterOutage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		final    int64
		state    string
		replaced bool
	}{
		{name: "charge", final: 1500, state: LiveSessionSettled},
		{name: "refund", state: LiveSessionFailed},
		{name: "replaced token", final: 1500, state: LiveSessionSettled, replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wallet := liveSessionTestStore(t)
			separateLogStore(t, tc.name == "charge")
			server := miniredis.RunT(t)
			previous := common.RDB
			client := redis.NewClient(&redis.Options{Addr: server.Addr()})
			common.RDB = client
			common.SetRedisEnabled(true)
			t.Cleanup(func() {
				require.NoError(t, client.Close())
				common.SetRedisEnabled(false)
				common.RDB = previous
			})
			ctx := context.Background()
			row := newLiveSessionFixture(wallet, "cache-outage", time.Now().UTC().Add(time.Minute).UnixMilli())
			require.NoError(t, ReserveLiveSession(ctx, row))
			before, err := CacheGetUserQuota(ctx, row.UserID)
			require.NoError(t, err)
			_, err = CacheGetTokenByKey(ctx, wallet.token.Key)
			require.NoError(t, err)

			server.SetError("ERR injected outage")
			require.NoError(t, SettleLiveSession(ctx, row.ID, row.LeaseOwner, tc.state, tc.final, `{}`, ConsumeLogReconcileDetail{Content: "bill"}))
			require.ErrorContains(t, FlushLiveSessionLogs(ctx), "drop the cached balances")
			deleted, err := DeleteFinishedLiveSessions(ctx, time.Now().Add(time.Hour).UnixMilli(), 100)
			require.NoError(t, err)
			require.Zero(t, deleted, "a session with stale caches is kept")
			server.SetError("")

			key := wallet.token.Key
			if tc.replaced {
				key = "replacement-token-key"
				require.NoError(t, DB.Model(&Token{}).Where("id = ?", row.TokenID).Updates(map[string]any{"uuid": uuid.NewString(), "key": key}).Error)
				_, err = CacheGetTokenByKey(ctx, key)
				require.NoError(t, err)
			}
			balance, err := GetUserQuota(row.UserID)
			require.NoError(t, err)
			require.NotEqual(t, before, balance)
			stale, err := CacheGetUserQuota(ctx, row.UserID)
			require.NoError(t, err)
			require.Equal(t, before, stale, "the outage left the old balance in the cache")

			require.NoError(t, retryLiveLogs(t))
			fresh, err := CacheGetUserQuota(ctx, row.UserID)
			require.NoError(t, err)
			require.Equal(t, balance, fresh)
			require.Equal(t, tc.replaced, server.Exists("token:"+key))
			require.NoError(t, retryLiveLogs(t))
			after, err := GetUserQuota(row.UserID)
			require.NoError(t, err)
			require.Equal(t, balance, after, "a repeated pass moves no money")
		})
	}
}
