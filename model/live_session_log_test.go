package model

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/config"
)

// A committed LOG_DB receipt is replayable when the main database cannot
// acknowledge it; retention cannot erase an undelivered journal.
func TestLiveSessionFinalLogAckLossAndRetention(t *testing.T) {
	wallet := liveSessionTestStore(t)
	oldLog, oldEnabled := LOG_DB, config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(true)
	logDB, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "split_log.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, logDB.AutoMigrate(&Log{}, &AsyncTaskLogReceipt{}))
	LOG_DB = logDB
	t.Cleanup(func() {
		LOG_DB = oldLog
		config.SetLogConsumeEnabled(oldEnabled)
		sqlDB, e := logDB.DB()
		require.NoError(t, e)
		require.NoError(t, sqlDB.Close())
	})
	ctx := context.Background()
	row := newLiveSessionFixture(wallet, "ack-loss", time.Now().UTC().Add(time.Minute).UnixMilli())
	row.ID = strings.Repeat("a", 40)
	require.LessOrEqual(t, len(liveLogReceiptPrefix+row.ID), 64)
	require.NoError(t, CreateLiveSession(ctx, row))
	require.NoError(t, MarkLiveSessionSettling(ctx, row.ID, row.LeaseOwner, "{}", 1000, 1500))
	require.NoError(t, DB.Exec(`CREATE TRIGGER fail_live_log_ack BEFORE UPDATE OF log_pending ON live_sessions WHEN OLD.log_pending=1 AND NEW.log_pending=0 BEGIN SELECT RAISE(ABORT,'injected acknowledgement failure'); END`).Error)
	applied, err := SettleLiveSessionQuota(ctx, row.ID, row.LeaseOwner, row.TokenID, row.UserID, 1500, LiveSessionSettled, &Log{UserId: row.UserID, ChannelId: row.ChannelID, RequestId: row.RequestID, ModelName: row.Model, Content: "synthetic completed bill"})
	require.NoError(t, err)
	require.True(t, applied)
	require.Error(t, DeliverLiveSessionLog(ctx, row.ID))
	var receipt AsyncTaskLogReceipt
	require.NoError(t, LOG_DB.Where("task_id = ?", liveLogReceiptPrefix+row.ID).Take(&receipt).Error)
	require.Positive(t, receipt.LogID)
	require.EqualValues(t, 1, receipt.Revision)
	stored, err := GetLiveSession(ctx, row.ID)
	require.NoError(t, err)
	require.True(t, stored.LogPending)
	// Retention even with a future cutoff cannot erase pending billing evidence.
	n, err := DeleteFinishedLiveSessions(ctx, time.Now().Add(time.Hour).UnixMilli(), 100)
	require.NoError(t, err)
	require.Zero(t, n)
	// Existing shared receipt cleanup recognizes live owners, not only AsyncTask.
	require.NoError(t, LOG_DB.Model(&AsyncTaskLogReceipt{}).Where("task_id = ?", receipt.TaskID).Update("created_at", time.Now().Add(-32*24*time.Hour).UnixMilli()).Error)
	require.NoError(t, CleanAsyncTaskLogReceipts(ctx, time.Now()))
	require.NoError(t, LOG_DB.Where("task_id = ?", receipt.TaskID).Take(&receipt).Error)
	require.NoError(t, DB.Exec("DROP TRIGGER fail_live_log_ack").Error)
	require.NoError(t, FlushLiveSessionLogs(ctx))
	require.NoError(t, DeliverLiveSessionLog(ctx, row.ID))
	stored, err = GetLiveSession(ctx, row.ID)
	require.NoError(t, err)
	require.False(t, stored.LogPending)
	require.Empty(t, stored.FinalLogPayload)
	var count int64
	require.NoError(t, LOG_DB.Model(&Log{}).Where("type = ?", LogTypeConsume).Count(&count).Error)
	require.EqualValues(t, 1, count)
	var log Log
	require.NoError(t, LOG_DB.First(&log, receipt.LogID).Error)
	require.Equal(t, 1500, log.Quota)
	// Wallet replay remains independent of log acknowledgement.
	applied, err = SettleLiveSessionQuota(ctx, row.ID, row.LeaseOwner, row.TokenID, row.UserID, 1500, LiveSessionSettled)
	require.NoError(t, err)
	require.False(t, applied)
	var u User
	require.NoError(t, DB.First(&u, row.UserID).Error)
	require.EqualValues(t, 1500, u.UsedQuota)
	require.Equal(t, 1, u.RequestCount)
}

// TestLiveSessionFinalLogPolicy preserves disabled logging and creation-refusal
// behavior while never updating a different channel sharing its numeric ID.
func TestLiveSessionFinalLogPolicy(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		enabled, refusal, provisional, reuseChannel bool
		total                                       int64
		logCount                                    int64
	}{
		{"logging-off", false, false, false, false, 1500, 0},
		{"refusal-without-provisional", true, true, false, false, 0, 0},
		{"refusal-with-provisional-logging-off", false, true, true, false, 0, 1},
		{"missing-provisional-paid", true, false, false, false, 1500, 1},
		{"reused-channel-id", true, false, false, true, 1500, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wallet := liveSessionTestStore(t)
			oldLog, oldEnabled := LOG_DB, config.IsLogConsumeEnabled()
			config.SetLogConsumeEnabled(tc.enabled)
			LOG_DB = DB
			require.NoError(t, LOG_DB.AutoMigrate(&Log{}, &AsyncTaskLogReceipt{}))
			t.Cleanup(func() { LOG_DB = oldLog; config.SetLogConsumeEnabled(oldEnabled) })
			ctx := context.Background()
			row := newLiveSessionFixture(wallet, "policy", time.Now().Add(time.Minute).UnixMilli())
			channelUUID := row.ChannelUUID
			if tc.reuseChannel {
				channelUUID = "reused-channel-id"
			}
			require.NoError(t, DB.Create(&Channel{Id: row.ChannelID, UUID: channelUUID, Name: "live-test-channel"}).Error)
			if tc.provisional {
				log := Log{Type: LogTypeProvisional, UserId: row.UserID, ChannelId: row.ChannelID, RequestId: row.RequestID, Quota: 1000}
				require.NoError(t, LOG_DB.Create(&log).Error)
				row.ProvisionalLogID = log.Id
			}
			require.NoError(t, CreateLiveSession(ctx, row))
			state := LiveSessionSettled
			var entry *Log
			if tc.refusal {
				state = LiveSessionFailed
			} else {
				entry = &Log{UserId: row.UserID, ChannelId: row.ChannelID, RequestId: row.RequestID, ModelName: row.Model, Content: "synthetic bill"}
			}
			require.NoError(t, MarkLiveSessionSettling(ctx, row.ID, row.LeaseOwner, "{}", 1000, tc.total))
			applied, err := SettleLiveSessionQuota(ctx, row.ID, row.LeaseOwner, row.TokenID, row.UserID, tc.total, state, entry)
			require.NoError(t, err)
			require.True(t, applied)
			require.NoError(t, DeliverLiveSessionLog(ctx, row.ID))
			require.NoError(t, DeliverLiveSessionLog(ctx, row.ID))
			var n int64
			require.NoError(t, LOG_DB.Model(&Log{}).Where("type = ?", LogTypeConsume).Count(&n).Error)
			require.Equal(t, tc.logCount, n)
			var user User
			require.NoError(t, DB.First(&user, row.UserID).Error)
			require.Equal(t, tc.total, user.UsedQuota)
			wantCount := 0
			if tc.total > 0 {
				wantCount = 1
			}
			require.Equal(t, wantCount, user.RequestCount)
			var channel Channel
			require.NoError(t, DB.First(&channel, row.ChannelID).Error)
			wantChannel := tc.total
			if tc.reuseChannel {
				wantChannel = 0
			}
			require.EqualValues(t, wantChannel, channel.UsedQuota)
		})
	}
}

// TestLiveFinalLogProjectionRoundTrip preserves all billing/audit fields and
// exact large metadata integers, while excluding database-managed identities.
func TestLiveFinalLogProjectionRoundTrip(t *testing.T) {
	user, token, channel := "user-uuid", "token-uuid", "channel-uuid"
	entry := Log{Id: 123, UUID: "generated-log-uuid", UpdatedAt: 999, UserId: 10, UserUUID: &user, CreatedAt: 111, Type: LogTypeConsume, Content: "final billing", Username: "user", TokenName: "name", TokenUUID: &token, ModelName: "model", OriginModelName: "origin", Quota: 500, PromptTokens: 14, CompletionTokens: 20, ChannelId: 11, ChannelUUID: &channel, ChannelName: "not persisted", RequestId: "request", TraceId: "trace", ElapsedTime: 321, IsStream: true, SystemPromptReset: true, CachedPromptTokens: 8, Metadata: LogMetadata{"large": json.Number("9007199254740993"), "nested": map[string]any{"duration": json.Number("12.75"), "ok": true}}}
	projection := newLiveFinalLog(entry)
	encoded, err := json.Marshal(projection)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "generated-log-uuid")
	require.NotContains(t, string(encoded), "updated_at")
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var decoded liveFinalLog
	require.NoError(t, decoder.Decode(&decoded))
	expected := entry
	expected.Id, expected.UUID, expected.UpdatedAt, expected.ChannelName = 0, "", 0, ""
	require.Equal(t, expected, decoded.log())
	// The old serialized ORM shape included database-managed fields. Decoding
	// it during a rolling upgrade must ignore those fields, preserving the bill.
	prior := append([]byte{}, encoded[:len(encoded)-1]...)
	prior = append(prior, []byte(`,"id":123,"uuid":"old","updated_at":999,"channel_name":"old"}`)...)
	decoder = json.NewDecoder(bytes.NewReader(prior))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&decoded))
	require.Equal(t, expected, decoded.log())
}
