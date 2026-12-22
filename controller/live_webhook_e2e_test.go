package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
)

// TestGPTLiveWebhookRejectsForgeries checks that every delivery that is not authentic is
// answered alike, starts nothing and proves nothing.
func TestGPTLiveWebhookRejectsForgeries(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, true)
	app := env.issue(ticketPlain)
	const bare = "018f0000-0000-7000-8000-000000009704"
	env.addChannel(9704, bare, liveTestProviderKey, 1, env.provider.URL)
	event := connectedEvent("evt_1", liveTestSessionID, time.Now(), app)
	answers := map[string]bool{}
	for name, forged := range map[string]delivery{
		"wrong secret":      {secret: "whsec_YW5vdGhlci13ZWJob29rLXNpZ25pbmctc2VjcmV0ISE="},
		"no signature":      {unsigned: true},
		"expired":           {at: time.Now().Add(-6 * time.Minute)},
		"from the future":   {at: time.Now().Add(6 * time.Minute)},
		"tampered":          {tamper: func(body string) string { return strings.Replace(body, liveTestSessionID, "live_other", 1) }},
		"whitespace added":  {tamper: func(body string) string { return body + "\n" }},
		"channel no secret": {channel: bare},
		"unknown channel":   {channel: "018f0000-0000-7000-8000-00000000ffff"},
		"malformed channel": {channel: "9703"},
	} {
		forged.event = event
		code, body := env.deliver(forged)
		require.Equal(t, http.StatusUnauthorized, code, name)
		answers[body] = true
	}
	require.Len(t, answers, 1, "the answers do not tell channels apart")
	require.Zero(t, env.sessions())
	env.requireWallet(0)

	code, _ := env.deliver(delivery{event: event + strings.Repeat(" ", 256<<10)})
	require.Equal(t, http.StatusRequestEntityTooLarge, code)

	// A forged delivery must not prove an endpoint.
	env.setSecret(9704, liveTicketSecret)
	_, _ = env.deliver(delivery{event: event, channel: bare, unsigned: true})
	proven, err := model.LiveWebhookProven(context.Background(), model.LiveWebhookID(bare, liveTicketSecret))
	require.NoError(t, err)
	require.False(t, proven)
}

// TestGPTLiveWebhookForeignEvents checks authentic events that name no ticket of this
// gateway: they are acknowledged and neither create nor charge a session.
func TestGPTLiveWebhookForeignEvents(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, false)
	env.setSecret(env.channelID, liveTicketSecret)
	member := func(value string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"one_api_ticket": json.RawMessage(value)}
	}
	now := time.Now()
	proven := func() bool {
		ok, err := model.LiveWebhookProven(context.Background(), model.LiveWebhookID(liveTestChannelUUID, liveTicketSecret))
		require.NoError(t, err)
		return ok
	}
	code, body := env.deliver(delivery{event: `{"id":"evt_0","object":"event","type":"response.completed","data":{"id":"resp_1"}}`})
	require.Equal(t, http.StatusOK, code, body)
	require.False(t, proven(), "another event type does not show that sessions are announced")

	for name, event := range map[string]string{
		"dashboard test":         connectedEvent("evt_1", "live_sample", now, nil),
		"other gateway":          connectedEvent("evt_2", "live_other", now, member(`"lc_00000000-0000-4000-8000-000000000000"`)),
		"malformed reference":    connectedEvent("evt_3", "live_other", now, member(`"../../x"`)),
		"reference not a text":   connectedEvent("evt_4", "live_other", now, member(`{"a":1}`)),
		"metadata not an object": `{"type":"live.transport.connected","created_at":1,"data":{"session_id":"live_other","type":"webrtc","app":"text"}}`,
		"no session":             `{"type":"live.transport.connected","created_at":1,"data":{}}`,
	} {
		code, body := env.deliver(delivery{event: event})
		require.Equal(t, http.StatusOK, code, "%s: %s", name, body)
		require.True(t, proven(), name)
	}
	require.NoError(t, model.WaitForBackgroundWorkers(context.Background()))
	require.Zero(t, env.sessions())
	require.Zero(t, env.attaches.Load())
	env.requireWallet(0)

	for name, event := range map[string]string{
		"not JSON":      `live.transport.connected`,
		"unknown shape": `{"type":"live.transport.connected","data":[]}`,
	} {
		code, _ := env.deliver(delivery{event: event})
		require.Equal(t, http.StatusServiceUnavailable, code, "%s must be delivered again", name)
	}
}

// TestGPTLiveWebhookBillsTheTicketsChannel checks an event that the webhook of another
// channel of the same provider project delivers, before and next to the ticket's own.
func TestGPTLiveWebhookBillsTheTicketsChannel(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, true)
	const second = "018f0000-0000-7000-8000-000000009704"
	env.addChannel(9704, second, liveTestProviderKey, -1, env.provider.URL)
	env.setSecret(9704, liveTicketSecret)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	event := connectedEvent("evt_1", liveTestSessionID, time.Now(), env.issue(ticketPlain))
	for _, channel := range []string{second, liveTestChannelUUID} {
		code, body := env.deliver(delivery{event: event, channel: channel})
		require.Equal(t, http.StatusOK, code, body)
	}
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
	require.Equal(t, env.channelID, row.ChannelID)
	require.Equal(t, int64(1), env.sessions())
}

// TestGPTLiveWebhookNotDurableIsRepeated checks that a delivery is acknowledged only once
// everything it requires is stored.
func TestGPTLiveWebhookNotDurableIsRepeated(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, liveTestQuota, true)
	event := connectedEvent("evt_1", liveTestSessionID, time.Now(), env.issue(ticketPlain))
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	require.NoError(t, model.DB.Migrator().RenameTable("live_sessions", "live_sessions_away"))
	code, body := env.deliver(delivery{event: event})
	require.Equal(t, http.StatusServiceUnavailable, code, body)
	require.NoError(t, model.DB.Migrator().RenameTable("live_sessions_away", "live_sessions"))
	require.Zero(t, env.sessions())
	code, body = env.deliver(delivery{event: event})
	require.Equal(t, http.StatusOK, code, body)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
}

// TestGPTLiveWebhookSilenceIsDetected checks the periodic control of a proven webhook: a
// direct WebRTC session that ran without a delivery ends the proof, and only that.
func TestGPTLiveWebhookSilenceIsDetected(t *testing.T) {
	for name, test := range map[string]struct {
		// script plays the direct session, announce delivers its webhook, and started and
		// verified are the ages of the session and of the proof.
		script            liveScript
		announce          bool
		started, verified time.Duration
		direct            int64
		silent            bool
	}{
		"silent":             {play([]string{liveStarted, liveClosed(5, 0)}, false), false, 11 * time.Minute, time.Hour, 0, true},
		"delivered":          {play([]string{liveStarted, liveClosed(5, 0)}, false), true, 11 * time.Minute, time.Hour, 0, false},
		"never connected":    {func(*websocket.Conn, *liveEnv) error { return nil }, false, 11 * time.Minute, time.Hour, 0, false},
		"still in time":      {play([]string{liveStarted, liveClosed(5, 0)}, false), false, 5 * time.Minute, time.Hour, 0, false},
		"before the proof":   {play([]string{liveStarted, liveClosed(5, 0)}, false), false, time.Hour, 30 * time.Minute, 0, false},
		"fork emits nothing": {play([]string{liveStarted, liveClosed(5, 0)}, false), false, 11 * time.Minute, time.Hour, model.LiveWebhookNotExpected, false},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newTicketEnv(t, liveTestQuota, true)
			env.sideband = test.script
			if name == "never connected" {
				env.attachCode.Store(http.StatusNotFound)
			}
			code, body := env.post(webrtcPlain)
			require.Equal(t, http.StatusCreated, code, body)
			_, row := env.settled(model.LiveSessionSettled)
			require.Zero(t, row.WebhookAtMs)
			if test.announce {
				code, body = env.deliver(delivery{event: connectedEvent("evt_1", liveTestSessionID, time.Now(), nil)})
				require.Equal(t, http.StatusOK, code, body)
				require.Positive(t, env.row().WebhookAtMs)
			}
			age := map[string]any{"started_at_ms": time.Now().Add(-test.started).UnixMilli()}
			if test.direct != 0 {
				age["webhook_at_ms"] = test.direct
			}
			require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).UpdateColumns(age).Error)
			require.NoError(t, model.DB.Model(&model.LiveWebhook{}).Where("1 = 1").
				UpdateColumn("verified_at_ms", time.Now().Add(-test.verified).UnixMilli()).Error)
			sweepLiveTickets(context.Background())
			code, body, _ = env.ticket("", ticketPlain, 0)
			if !test.silent {
				require.Equal(t, http.StatusCreated, code, body)
				return
			}
			require.Equal(t, http.StatusServiceUnavailable, code, body)
			require.Contains(t, body, "live_webhook_not_ready")
			// The next delivery restores the proof, and an old session does not end it again.
			code, body = env.deliver(delivery{event: connectedEvent("evt_2", "live_sample", time.Now(), nil)})
			require.Equal(t, http.StatusOK, code, body)
			sweepLiveTickets(context.Background())
			env.issue(ticketPlain)
		})
	}
}

// TestGPTLiveWebhookExpectedOnlyForDirectSessions checks which sessions count as announced
// by the provider: a direct WebRTC session, but neither a fork nor a call.
func TestGPTLiveWebhookExpectedOnlyForDirectSessions(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, false)
	env.create = answer(http.StatusCreated, "application/json", `{"session":{"id":"live_test_1"},"transport":{"type":"sip"}}`)
	env.sideband = play([]string{liveStarted, liveClosed(5, 0)}, false)
	code, body := env.post(sipOutbound)
	require.Equal(t, http.StatusCreated, code, body)
	_, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, model.LiveWebhookNotExpected, row.WebhookAtMs)

	env.other = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/live/sessions/live_test_1/fork" {
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"session":{"id":"live_fork"},"transport":{"type":"webrtc","sdp":"v=0"}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
	useFastLiveTimings(t)
	code, body = env.call(http.MethodPost, liveOwnedPath+"/fork", `{"transport":{"type":"webrtc","sdp":"v=0"}}`, 0)
	require.Equal(t, http.StatusCreated, code, body)
	fork := env.awaitRow("the fork must settle", func(row model.LiveSession) bool {
		return row.ProviderSessionID == "live_fork" && row.State == model.LiveSessionSettled
	})
	require.Equal(t, model.LiveTransportWebRTC, fork.Transport)
	require.Equal(t, model.LiveWebhookNotExpected, fork.WebhookAtMs)
}

// TestGPTLiveWebhookSecretNeverLogged runs issue, delivery, forgery, refusal and sweep and
// checks that neither a log entry nor an answer holds the signing secret.
func TestGPTLiveWebhookSecretNeverLogged(t *testing.T) {
	useFastLiveTimings(t)
	core, logs := observer.New(zapcore.DebugLevel)
	captured, err := glog.New(glog.WithName("live-secret"), glog.WithLevel(glog.LevelDebug),
		glog.WithZapOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core })))
	require.NoError(t, err)
	previous := logger.Logger
	logger.Logger = captured
	t.Cleanup(func() { logger.Logger = previous })
	env := newTicketEnv(t, liveTestQuota, true)
	env.logger = captured
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	var answers strings.Builder
	keep := func(_ int, body string) { answers.WriteString(body) }
	app := env.issue(ticketPlain)
	event := connectedEvent("evt_1", liveTestSessionID, time.Now(), app)
	keep(env.deliver(delivery{event: event}))
	env.settled(model.LiveSessionSettled)
	keep(env.deliver(delivery{event: event, unsigned: true}))
	keep(env.deliver(delivery{event: "x"}))
	sweepLiveTickets(context.Background())
	for _, broken := range []string{"whsec_unusable-secret-value!", "short-secret"} {
		env.setSecret(env.channelID, broken)
		code, body, _ := env.ticket("", ticketPlain, 0)
		require.Equal(t, http.StatusServiceUnavailable, code)
		keep(code, body)
	}
	require.Greater(t, logs.Len(), 5)
	for _, entry := range logs.All() {
		_, err := fmt.Fprintf(&answers, "%s %v\n", entry.Message, entry.ContextMap())
		require.NoError(t, err)
	}
	for _, secret := range []string{strings.TrimPrefix(liveTicketSecret, "whsec_"), "live-test-webhook-signing-secret", "unusable-secret-value", "short-secret", "private words"} {
		require.NotContains(t, answers.String(), secret)
	}
	require.NoError(t, model.WaitForBackgroundWorkers(context.Background()))
}
