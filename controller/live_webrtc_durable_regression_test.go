package controller

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

func TestGPTLiveWebRTCSettlementRenewalFailureDoesNotPostWallet(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.sideband = sidebandFrames([]string{`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":120,"active_seconds":120,"paused_seconds":0}}`}, false, nil)
	require.NoError(t, model.DB.Exec(`CREATE TRIGGER fail_live_renewal BEFORE UPDATE OF lease_until_ms ON live_sessions WHEN OLD.state='settling' AND NEW.state='settling' AND NEW.lease_until_ms>0 BEGIN SELECT RAISE(ABORT,'injected renewal failure'); END`).Error)
	require.Equal(t, http.StatusCreated, env.create(webrtcAudioRequest).Code)
	row := awaitInterruptedWebRTCSettlement(t, env)
	assertWebRTCWalletStillReserved(t, env, row)
	require.NoError(t, model.DB.Exec("DROP TRIGGER fail_live_renewal").Error)
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).Update("lease_until_ms", 0).Error)
	recoverLiveSessions(context.Background())
	used, balance := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, int64(50_000), used)
	require.Equal(t, env.quota-50_000, balance)
}

func TestGPTLiveWebRTCReceiptCrashBoundary(t *testing.T) {
	for _, tc := range []struct{ seconds, quota int64 }{{120, 50000}, {30, 12500}} {
		t.Run(fmt.Sprint(tc.seconds), func(t *testing.T) {
			env := newWebRTCEnv(t, 10_000_000)
			env.sideband = func(conn *websocket.Conn, env *webrtcEnv) error {
				frame := fmt.Sprintf(`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":%d,"active_seconds":%d,"paused_seconds":0}}`, tc.seconds, tc.seconds)
				return sidebandFrames([]string{frame}, false, nil)(conn, env)
			}
			require.NoError(t, model.DB.Exec(`CREATE TRIGGER fail_live_receipt BEFORE UPDATE OF state ON live_sessions WHEN NEW.state='settled' BEGIN SELECT RAISE(ABORT,'injected receipt failure'); END`).Error)
			require.Equal(t, http.StatusCreated, env.create(webrtcAudioRequest).Code)
			row := awaitInterruptedWebRTCSettlement(t, env)
			assertWebRTCWalletStillReserved(t, env, row)
			require.NoError(t, model.DB.Exec("DROP TRIGGER fail_live_receipt").Error)
			require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).Update("lease_until_ms", 0).Error)
			recoverLiveSessions(context.Background())
			used, balance := env.awaitSession(model.LiveSessionSettled)
			require.Equal(t, tc.quota, used)
			require.Equal(t, env.quota-tc.quota, balance)
			recoverLiveSessions(context.Background())
			used, balance = env.awaitSession(model.LiveSessionSettled)
			require.Equal(t, tc.quota, used)
			require.Equal(t, env.quota-tc.quota, balance)
		})
	}
}

func awaitInterruptedWebRTCSettlement(t *testing.T, env *webrtcEnv) model.LiveSession {
	t.Helper()
	var row model.LiveSession
	require.Eventually(t, func() bool {
		if err := model.DB.Where("channel_id = ?", env.channelID).Take(&row).Error; err != nil {
			return false
		}
		return row.State == model.LiveSessionSettling || row.State == model.LiveSessionSettled
	}, 10*time.Second, 20*time.Millisecond)
	require.Never(t, func() bool {
		var stored model.LiveSession
		if err := model.DB.Where("id = ?", row.ID).Take(&stored).Error; err != nil {
			return false
		}
		return stored.State == model.LiveSessionSettled
	}, 500*time.Millisecond, 20*time.Millisecond)
	require.Equal(t, model.LiveSessionSettling, row.State)
	return row
}

func assertWebRTCWalletStillReserved(t *testing.T, env *webrtcEnv, row model.LiveSession) {
	t.Helper()
	var token model.Token
	var user model.User
	require.NoError(t, model.DB.First(&token, env.tokenID).Error)
	require.NoError(t, model.DB.First(&user, env.userID).Error)
	require.Equal(t, row.ReservedQuota, token.UsedQuota)
	require.Equal(t, env.quota-row.ReservedQuota, user.Quota)
}
