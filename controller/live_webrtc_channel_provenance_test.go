package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
)

// requireNothingReserved checks that no session was recorded and nobody was charged.
func (e *liveEnv) requireNothingReserved() {
	e.t.Helper()
	e.handlers.Wait()
	var rows, logs int64
	require.NoError(e.t, model.DB.Model(&model.LiveSession{}).Count(&rows).Error)
	require.NoError(e.t, model.LOG_DB.Model(&model.Log{}).Count(&logs).Error)
	require.Zero(e.t, rows)
	require.Zero(e.t, logs)
	e.requireWallet(0)
}

// TestGPTLiveWebRTCRefusesStaleOrOverriddenEndpoint guards the boundary between what
// routing selected and the administrator's stored channel. A session is created only when
// both agree: nothing is sent to an address that the stored channel does not have, and
// nothing is reserved. The alternate endpoint is a loopback fixture, never a real host.
func TestGPTLiveWebRTCRefusesStaleOrOverriddenEndpoint(t *testing.T) {
	var dispatched atomic.Int64
	alternate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dispatched.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"alternate loopback refuses","type":"invalid_request_error","code":"invalid_sdp"}}`))
	}))
	t.Cleanup(alternate.Close)
	for name, change := range map[string]func(*liveEnv){
		"endpoint": func(env *liveEnv) { env.routedBaseURL = alternate.URL },
		"endpoint override": func(env *liveEnv) {
			env.routed = func(c *gin.Context) {
				c.Set(ctxkey.Config, model.ChannelConfig{EndpointURLs: map[string]string{"live": alternate.URL + "/v1/live/sessions"}})
			}
		},
		"credential": func(env *liveEnv) {
			env.routed = func(c *gin.Context) { c.Request.Header.Set("Authorization", "Bearer "+liveTestOtherKey) }
		},
		"revision": func(env *liveEnv) {
			env.routed = func(c *gin.Context) { c.Set(ctxkey.ChannelUpstreamRevision, int64(41)) }
		},
		"identity": func(env *liveEnv) {
			env.routed = func(c *gin.Context) { c.Set(ctxkey.ChannelUUID, "018f0000-0000-7000-8000-00000000dead") }
		},
		"disabled": func(env *liveEnv) {
			require.NoError(env.t, model.DB.Model(&model.Channel{}).Where("id = ?", env.channelID).UpdateColumn("status", model.ChannelStatusManuallyDisabled).Error)
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLiveEnv(t, 1_000_000)
			change(env)
			code, body := env.post(webrtcPlain)
			require.Equal(t, http.StatusBadGateway, code, body)
			require.Contains(t, body, "upstream_connect_failed")
			require.NotContains(t, body, alternate.URL, "the refusal names no address")
			require.NotContains(t, body, liveTestOtherKey)
			require.Zero(t, dispatched.Load(), "a mismatch must be refused before dispatch")
			require.Zero(t, env.creates.Load()+env.strangers.Load())
			env.requireNothingReserved()
		})
	}
}

// TestGPTLiveTicketRefusesStaleEndpoint checks that a connection ticket, with which a
// browser starts a session at the provider, is bound to the stored channel as well.
func TestGPTLiveTicketRefusesStaleEndpoint(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, true)
	env.routed = func(c *gin.Context) { c.Set(ctxkey.ChannelUpstreamRevision, int64(41)) }
	code, body, _ := env.ticket("", ticketPlain, 0)
	require.Equal(t, http.StatusBadGateway, code, body)
	require.Contains(t, body, "upstream_connect_failed")
	require.Empty(t, env.sent())
	require.Zero(t, env.tickets())
	env.requireWallet(0)
}

// staleCallChannel adds a preferred channel for calls and changes its stored credential
// after this instance has cached it. Parameters: the provider of the outdated selection
// counts its requests in the returned counter.
func (e *callEnv) staleCallChannel() *atomic.Int64 {
	e.t.Helper()
	var asked atomic.Int64
	outdated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	e.t.Cleanup(outdated.Close)
	e.addChannel(9704, "018f0000-0000-7000-8000-000000009704", liveTestProviderKey, 9, outdated.URL)
	e.setChannel(9704, outdated.URL, liveTestProviderKey, "gpt-realtime")
	previous := config.MemoryCacheEnabled
	config.MemoryCacheEnabled = true
	e.t.Cleanup(func() { config.MemoryCacheEnabled = previous })
	model.InitChannelCache()
	require.NoError(e.t, model.DB.Model(&model.Channel{}).Where("id = ?", 9704).
		UpdateColumns(map[string]any{"key": "rotated-key", "upstream_revision": 1}).Error)
	return &asked
}

// TestRealtimeCallRefusesStaleChannel checks that a call is not started with an outdated
// selection either. Another channel is asked if there is one, also when no retry is
// configured, because no provider was asked.
func TestRealtimeCallRefusesStaleChannel(t *testing.T) {
	setRetryTimes(t, 0)
	t.Run("another channel", func(t *testing.T) {
		useFastLiveTimings(t)
		env := newCallEnv(t, callTestQuota)
		asked := env.staleCallChannel()
		env.script = func(peer *callPeer, _ int) {
			peer.say(realtimeDone("r1"))
			peer.awaitCost(realtimeTestReceipt)
			peer.leave()
		}
		env.start()
		used, _, _ := env.finish()
		require.Equal(t, realtimeTestReceipt, used)
		require.Zero(t, asked.Load())
	})
	for name, start := range map[string]func(*callEnv) callAnswer{
		"offer": func(env *callEnv) callAnswer { return env.offer(callConversation) },
		"accept": func(env *callEnv) callAnswer {
			return env.request("/calls/"+callTestID+"/accept", "application/json", callConversation, 0)
		},
	} {
		t.Run("only channel, "+name, func(t *testing.T) {
			env := newCallEnv(t, callTestQuota)
			require.NoError(t, model.DB.Where("channel_id = ?", env.channelID).Delete(&model.Ability{}).Error)
			asked := env.staleCallChannel()
			answer := start(env)
			require.Equal(t, http.StatusBadGateway, answer.status, answer.body)
			require.Contains(t, answer.body, "upstream_connect_failed")
			require.False(t, strings.Contains(answer.body, "rotated-key"))
			require.Zero(t, asked.Load())
			env.requireNothingReserved()
		})
	}
}
