package model

import (
	"context"
	"strconv"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
)

func TestLiveSessionCacheRecoveryPreservesReplacementToken(t *testing.T) {
	wallet := liveSessionTestStore(t)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	oldRedis, oldLogEnabled := common.RDB, config.IsLogConsumeEnabled()
	common.RDB = client
	common.SetRedisEnabled(true)
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() {
		common.RDB = oldRedis
		common.SetRedisEnabled(false)
		config.SetLogConsumeEnabled(oldLogEnabled)
		require.NoError(t, client.Close())
	})
	ctx := context.Background()
	row := newLiveSessionFixture(wallet, "cache-replacement", time.Now().Add(time.Minute).UnixMilli())
	require.NoError(t, CreateLiveSession(ctx, row))
	require.NoError(t, MarkLiveSessionSettling(ctx, row.ID, row.LeaseOwner, "{}", 1000, 1500))
	_, err := CacheGetUserQuota(ctx, row.UserID)
	require.NoError(t, err)
	_, err = CacheGetTokenByKey(ctx, wallet.token.Key)
	require.NoError(t, err)
	server.SetError("ERR synthetic Redis outage")
	applied, err := SettleLiveSessionQuota(ctx, row.ID, row.LeaseOwner, row.TokenID, row.UserID, 1500, LiveSessionSettled)
	require.NoError(t, err)
	require.True(t, applied)
	server.SetError("")
	stored, err := GetLiveSession(ctx, row.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.CacheNextAttemptAt)
	require.False(t, stored.LogPending)
	n, err := DeleteFinishedLiveSessions(ctx, time.Now().Add(time.Hour).UnixMilli(), 100)
	require.NoError(t, err)
	require.Zero(t, n)
	// The numeric token ID is reused but its immutable UUID/key differ.
	replacementKey := "synthetic-replacement-token"
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", row.TokenID).Updates(map[string]any{"uuid": uuid.NewString(), "key": replacementKey}).Error)
	_, err = CacheGetTokenByKey(ctx, replacementKey)
	require.NoError(t, err)
	require.True(t, server.Exists("token:"+replacementKey))
	require.NoError(t, FlushLiveSessionCaches(ctx))
	require.True(t, server.Exists("token:"+replacementKey), "old receipt cannot invalidate an unrelated token")
	require.False(t, server.Exists("user_quota:"+strconv.Itoa(row.UserID)))
	stored, err = GetLiveSession(ctx, row.ID)
	require.NoError(t, err)
	require.Nil(t, stored.CacheNextAttemptAt)
	require.NoError(t, FlushLiveSessionCaches(ctx))
	var user User
	require.NoError(t, DB.First(&user, row.UserID).Error)
	require.EqualValues(t, 1500, user.UsedQuota)
	require.Equal(t, 1, user.RequestCount)
}
