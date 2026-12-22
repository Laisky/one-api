package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

const (
	// webrtcAnswerAudio is an SDP answer accepting audio only.
	webrtcAnswerAudio = "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n"
	// webrtcAnswerVideo is an SDP answer that also accepts incoming video.
	webrtcAnswerVideo = webrtcAnswerAudio + "m=video 9 UDP/TLS/RTP/SAVPF 102\r\na=recvonly\r\n"
	// webrtcAnswerSessionDirection accepts video through a session-level direction.
	webrtcAnswerSessionDirection = "v=0\r\na=recvonly\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\nm=video 9 UDP/TLS/RTP/SAVPF 102\r\n"
	// webrtcOfferVideo is an SDP offer sending audio and video.
	webrtcOfferVideo = "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\nm=video 9 UDP/TLS/RTP/SAVPF 102\r\na=sendonly\r\n"

	webrtcPlain   = `{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":"v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\n"}}`
	webrtcBackend = `{"session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}},"transport":{"type":"webrtc","sdp":"v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\n"}}`
)

// hold keeps a provider socket open until the gateway leaves it.
func hold(conn *websocket.Conn) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

// TestGPTLiveWebRTCSessionSettlesExactly creates a session, checks that the provider
// received a locked data channel, and settles its sideband receipts exactly.
func TestGPTLiveWebRTCSessionSettlesExactly(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = play([]string{liveStarted, liveDelegation1, liveReceipt1, liveClosed(70, 20)}, false)
	code, body := env.post(webrtcBackend)
	require.Equal(t, http.StatusCreated, code, body)
	require.Contains(t, body, liveTestSessionID)
	require.Contains(t, body, "m=audio")
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, 33_820+liveTestWarmUp, used)
	require.Equal(t, liveTestSessionID, row.ProviderSessionID)

	received, _ := env.received.Load().(string)
	var sent struct {
		Session struct {
			Model  string `json:"model"`
			Client struct {
				DataChannel struct {
					Events []string `json:"allowed_client_events"`
				} `json:"data_channel"`
			} `json:"client"`
			Delegation struct {
				Responses struct {
					MaxOutput   int    `json:"max_output_tokens"`
					ServiceTier string `json:"service_tier"`
				} `json:"responses"`
			} `json:"delegation"`
		} `json:"session"`
	}
	require.NoError(t, json.Unmarshal([]byte(received), &sent))
	require.NotEmpty(t, sent.Session.Client.DataChannel.Events)
	require.NotContains(t, sent.Session.Client.DataChannel.Events, "session.update", "the browser must not change delegation unseen")
	require.Equal(t, 2_048, sent.Session.Delegation.Responses.MaxOutput)
	require.Equal(t, "default", sent.Session.Delegation.Responses.ServiceTier)
}

// TestGPTLiveWebRTCVideoRate bills an accepted video session at the video rate, also
// when only a session-level direction accepts the video, and an audio answer to a
// video offer at the audio rate.
func TestGPTLiveWebRTCVideoRate(t *testing.T) {
	offer, err := json.Marshal(webrtcOfferVideo)
	require.NoError(t, err)
	for name, test := range map[string]struct {
		answer string
		want   int64
	}{
		"accepted":           {webrtcAnswerVideo, 35_000},
		"session direction":  {webrtcAnswerSessionDirection, 35_000},
		"declined by answer": {webrtcAnswerAudio, 25_000},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLiveEnv(t, liveTestQuota)
			env.answer = test.answer
			env.sideband = play([]string{liveClosed(60, 0)}, false)
			code, body := env.post(`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":` + string(offer) + `}}`)
			require.Equal(t, http.StatusCreated, code, body)
			used, _ := env.settled(model.LiveSessionSettled)
			require.Equal(t, test.want, used)
		})
	}
}

// TestGPTLiveWebRTCExhaustionClosesThroughSideband checks that unfundable backend work
// closes the session through the sideband and that its calls are charged.
func TestGPTLiveWebRTCExhaustionClosesThroughSideband(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, 300_000)
	env.sideband = play([]string{liveStarted, liveDelegation1, liveDelegation2}, true, liveClosed(5, 0))
	code, body := env.post(webrtcBackend)
	require.Equal(t, http.StatusCreated, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(1), env.closes.Load(), "the sideband asked the provider to close")
	require.Equal(t, 2_084+2*liveTestCallEstimate+liveTestWarmUp, used)
	require.Contains(t, row.SettlementLog, `"live_stop_reason":"insufficient_quota"`)
}

// TestGPTLiveWebRTCCreationOutcomes checks what a failed creation costs: nothing when
// the provider refused, and the first minute when a session may exist.
func TestGPTLiveWebRTCCreationOutcomes(t *testing.T) {
	reply := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	for name, test := range map[string]struct {
		create http.HandlerFunc
		status int
		want   int64
		state  string
		text   string
	}{
		"refused":   {reply(400, `{"error":{"type":"invalid_request_error","code":"invalid_sdp","message":"The SDP offer is invalid."}}`), 400, 0, model.LiveSessionFailed, "The SDP offer is invalid."},
		"provider":  {reply(500, `{"error":{"message":"server error"}}`), 500, 0, model.LiveSessionFailed, ""},
		"gateway":   {reply(502, `bad gateway`), 502, liveTestDurationHold + liveTestWarmUp, model.LiveSessionSettled, "did not confirm"},
		"no id":     {reply(201, `{"session":{},"transport":{"type":"webrtc","sdp":"v=0"}}`), 502, liveTestDurationHold + liveTestWarmUp, model.LiveSessionSettled, "did not confirm"},
		"unsafe id": {reply(201, `{"session":{"id":"../x"},"transport":{"type":"webrtc","sdp":"v=0"}}`), 502, liveTestDurationHold + liveTestWarmUp, model.LiveSessionSettled, "did not confirm"},
		"cut": {func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, 502, liveTestDurationHold + liveTestWarmUp, model.LiveSessionSettled, "did not confirm"},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLiveEnv(t, liveTestQuota)
			env.create = test.create
			code, body := env.post(webrtcBackend)
			require.Equal(t, test.status, code, body)
			require.Contains(t, body, test.text)
			used, _ := env.settled(test.state)
			require.Equal(t, test.want, used)
			require.Equal(t, int64(1), env.creates.Load(), "a creation is never repeated")
			require.Zero(t, env.attaches.Load())
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.provider.Close()
		code, body := env.post(webrtcBackend)
		require.Equal(t, http.StatusBadGateway, code, body)
		used, _ := env.settled(model.LiveSessionFailed)
		require.Zero(t, used)
	})
}

// TestGPTLiveWebRTCPolicyRefusalNeverCreates checks that unusable, unbillable and
// unauthorized settings are refused before any provider call or reservation.
func TestGPTLiveWebRTCPolicyRefusalNeverCreates(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.allowed = "gpt-live-1.2,gpt-6-sol"
	transport := `,"transport":{"type":"webrtc","sdp":"v=0"}}`
	delegate := func(settings string) string {
		return `{"session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{` + settings + `}}}` + transport
	}
	for body, status := range map[string]int{
		delegate(`"model":"gpt-6-sol","tools":[{"type":"future_paid_tool"}]`):         http.StatusBadRequest,
		delegate(`"model":"gpt-6.1-terra"`):                                           http.StatusForbidden,
		`{"session":{"model":"gpt-live-1.2","triggers":[{"type":"x"}]}` + transport:   http.StatusForbidden,
		`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":""}}`: http.StatusBadRequest,
		`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"carrier-pigeon"}}`:  http.StatusBadRequest,
		`{"session":{"model":"gpt-live-1.2","Model":"gpt-live-1"}` + transport:        http.StatusBadRequest,
	} {
		code, answer := env.post(body)
		require.Equal(t, status, code, "%s: %s", body, answer)
	}
	require.Zero(t, env.creates.Load())
	env.requireWallet(0)
}

// TestGPTLiveWebRTCGoneSessionChargesObservableTime checks a session that the provider
// no longer knows: it is charged for the time it can have run, and for the backend
// work that can have run in it.
func TestGPTLiveWebRTCGoneSessionChargesObservableTime(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.attachCode.Store(http.StatusNotFound)
	code, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusCreated, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	require.GreaterOrEqual(t, env.attaches.Load(), int64(3))
	require.GreaterOrEqual(t, used, int64(6_250), "initialization plus elapsed time")
	require.Contains(t, row.SettlementLog, `"estimated_charge":true`)
}

// TestGPTLiveWebRTCReconnectGap checks that work which can have run while the sideband
// was down is assumed, and that a session followed without a gap assumes nothing.
func TestGPTLiveWebRTCReconnectGap(t *testing.T) {
	for name, outage := range map[string]time.Duration{"replayed": 0, "missed": 250 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) {
				timings.ReplayWindow, timings.CallSpacing = 150*time.Millisecond, time.Minute
			})
			env := newLiveEnv(t, liveTestQuota)
			env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
				if env.attaches.Load() == 1 {
					if outage > 0 {
						env.attachCode.Store(http.StatusServiceUnavailable)
						time.AfterFunc(outage, func() { env.attachCode.Store(0) })
					}
					return writeFrames(conn, liveStarted, liveDelegation1, liveReceipt1)
				}
				// The provider replays the receipt; it must not be charged twice.
				return writeFrames(conn, liveReceipt1, liveClosed(60, 0))
			}
			code, body := env.post(webrtcBackend)
			require.Equal(t, http.StatusCreated, code, body)
			used, row := env.settled(model.LiveSessionSettled)
			want := 25_000 + 1_320 + liveTestWarmUp
			if outage > 0 {
				// One assumed gpt-6-sol call: 32,768 written input and 2,048 output tokens.
				want += 32_768*5/4 + 2_048*5
				require.Contains(t, row.SettlementLog, "backend_work_unobserved")
			}
			require.Equal(t, want, used)
		})
	}
}

// TestGPTLiveWebRTCIgnoredClose checks that a provider which ignores session.close
// cannot keep a stopped session open, and that the session is then charged by time.
func TestGPTLiveWebRTCIgnoredClose(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Lifetime = 50 * time.Millisecond })
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		for {
			if env.awaitClose(conn) != nil {
				return nil
			}
		}
	}
	code, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusCreated, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	require.Greater(t, env.closes.Load(), int64(1), "session.close is repeated")
	require.GreaterOrEqual(t, used, int64(6_250))
	require.Contains(t, row.SettlementLog, `"live_stop_reason":"session_lifetime_exceeded"`)
}

// TestGPTLiveWebRTCActivationFailure checks a session whose provider identity cannot be
// stored: no instance could follow it after a crash, so it is closed at once.
func TestGPTLiveWebRTCActivationFailure(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	_, refused := env.failWrites("live_sessions", func(values map[string]any) bool {
		_, activation := values["provider_session_id"]
		return activation
	})
	env.sideband = play(nil, true, liveClosed(3, 0))
	code, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusInternalServerError, code, body)
	require.NotContains(t, body, "m=audio", "the caller cannot join the session")
	used, _ := env.settled(model.LiveSessionSettled)
	require.GreaterOrEqual(t, refused.Load(), int64(liveActivationAttempts))
	require.Equal(t, int64(1), env.closes.Load())
	require.Equal(t, int64(1_250), used, "the final usage is still charged exactly")
}

// TestGPTLiveWebRTCShutdownDetachesThenAdopts simulates a deploy: the stopping process
// leaves the session running, and the next one adopts it without charging the replayed
// receipt again.
func TestGPTLiveWebRTCShutdownDetachesThenAdopts(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	lifecycle, stop := context.WithCancel(context.Background())
	SetLiveSessionLifecycleContext(lifecycle)
	t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			err := writeFrames(conn, liveStarted, liveDelegation1, liveReceipt1)
			hold(conn)
			return err
		}
		return writeFrames(conn, liveReceipt1, liveClosed(80, 0))
	}
	code, body := env.post(webrtcBackend)
	require.Equal(t, http.StatusCreated, code, body)
	env.awaitRow("the backend receipt must be checkpointed", func(row model.LiveSession) bool { return row.CommittedQuota >= 6_250+1_320 })
	stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, model.WaitForBackgroundWorkers(ctx))
	row := env.row()
	require.Zero(t, row.LeaseUntilMs, "shutdown releases the lease for immediate adoption")
	require.Equal(t, model.LiveSessionActive, row.State, "the session keeps running across the deploy")
	require.Zero(t, env.closes.Load())

	SetLiveSessionLifecycleContext(context.Background())
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(2), env.attaches.Load())
	// 80 s = 33,333.3 quota plus the 1,320-quota receipt, rounded once, and the warm-up.
	require.Equal(t, 34_654+liveTestWarmUp, used)
}
