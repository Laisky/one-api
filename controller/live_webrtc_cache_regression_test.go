package controller

import (
	"context"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
)

func TestGPTLiveWebRTCTerminalCacheRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		total int64
		state string
	}{
		{"charge", 2000, model.LiveSessionSettled},
		{"refusal_refund", 0, model.LiveSessionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newWebRTCEnv(t, 1000000)
			config.SetLogConsumeEnabled(false)
			ctx := context.Background()
			server := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: server.Addr()})
			oldRedis := common.RDB
			common.RDB = client
			common.SetRedisEnabled(true)
			t.Cleanup(func() { common.SetRedisEnabled(false); common.RDB = oldRedis; require.NoError(t, client.Close()) })
			// Exact persisted admission reservation already debited before provider work.
			const reserved int64 = 1000
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", env.userID).Update("quota", env.quota-reserved).Error)
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", env.tokenID).Updates(map[string]any{"remain_quota": env.quota - reserved, "used_quota": reserved}).Error)
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, env.userID).Error)
			require.NoError(t, model.DB.First(&token, env.tokenID).Error)
			row := &model.LiveSession{UserID: env.userID, UserUUID: user.UUID, Username: user.Username, TokenID: env.tokenID, TokenUUID: token.UUID, TokenName: token.Name, ChannelID: env.channelID, ChannelUUID: env.channelUUID, ChannelType: 1, Model: "gpt-live", OriginModel: "gpt-live", BackendModel: "gpt-live", GroupRatio: 1, StartedAtMs: time.Now().UnixMilli(), InitialQuota: reserved, LeaseOwner: "terminal-cache-owner", LeaseUntilMs: time.Now().Add(time.Minute).UnixMilli()}
			require.NoError(t, model.CreateLiveSession(ctx, row))
			require.NoError(t, model.MarkLiveSessionSettling(ctx, row.ID, row.LeaseOwner, "{}", reserved, tc.total))
			oldUser, err := model.CacheGetUserQuota(ctx, env.userID)
			require.NoError(t, err)
			oldToken, err := model.ValidateUserToken(ctx, token.Key)
			require.NoError(t, err)
			require.Equal(t, env.quota-reserved, oldUser)
			require.Equal(t, env.quota-reserved, oldToken.RemainQuota)
			// Redis outage at commit, then crashed worker before any post-commit refresh.
			server.SetError("ERR injected post-wallet cache outage")
			applied, err := model.SettleLiveSessionQuota(ctx, row.ID, row.LeaseOwner, row.TokenID, row.UserID, tc.total, tc.state)
			require.NoError(t, err)
			require.True(t, applied)
			server.SetError("")
			want := env.quota - tc.total
			actual, err := model.GetUserQuota(env.userID)
			require.NoError(t, err)
			require.Equal(t, want, actual)
			require.NotEqual(t, oldUser, want)
			// Actual terminal recovery, without relying on log-enabled state or TTL.
			recoverLiveSessions(ctx)
			got, err := model.CacheGetUserQuota(ctx, env.userID)
			require.NoError(t, err)
			require.Equal(t, want, got, "paid admission must see committed balance before TTL")
			cached, err := model.ValidateUserToken(ctx, token.Key)
			require.NoError(t, err)
			require.Equal(t, want, cached.RemainQuota, "token auth must see committed balance before TTL")
			require.Equal(t, tc.total, cached.UsedQuota)
			recoverLiveSessions(ctx)
			actual, err = model.GetUserQuota(env.userID)
			require.NoError(t, err)
			require.Equal(t, want, actual, "cache recovery must not touch wallet")
		})
	}
}
