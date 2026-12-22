package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// webrtcAnswerAudio is an SDP answer accepting audio only.
const webrtcAnswerAudio = "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n"

// webrtcAnswerVideo is an SDP answer that also accepts incoming video.
const webrtcAnswerVideo = webrtcAnswerAudio + "m=video 9 UDP/TLS/RTP/SAVPF 102\r\na=recvonly\r\n"

// webrtcOfferVideo is an SDP offer sending audio and video.
const webrtcOfferVideo = "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\nm=video 9 UDP/TLS/RTP/SAVPF 102\r\na=sendonly\r\n"

// webrtcEnv runs the production WebRTC handler, monitor and recovery against
// a loopback provider (REST creation plus sideband WebSocket) and SQLite.
type webrtcEnv struct {
	t             *testing.T
	userID        int
	tokenID       int
	channelID     int
	channelUUID   string
	quota         int64
	gateway       *gin.Engine
	createdBody   atomic.Value
	creates       atomic.Int64
	attaches      atomic.Int64
	closes        atomic.Int64
	answer        string
	createCode    int
	sideband      func(conn *websocket.Conn, env *webrtcEnv) error
	attachCode    int
	baseURL       string
	routedBaseURL string
	mu            sync.Mutex
}

// newWebRTCEnv provisions the ledger, channel and loopback provider.
// Parameters: t owns cleanup and quota seeds the user and finite token.
// Returns: the fixture; callers set answer/createCode/sideband before use.
func newWebRTCEnv(t *testing.T, quota int64) *webrtcEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	setupTokenAuthListModelsEnv(t)
	sqlDB, err := model.DB.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	previousLog, previousBatch := model.LOG_DB, config.BatchUpdateEnabled
	previousLogEnabled := config.IsLogConsumeEnabled()
	model.LOG_DB, config.BatchUpdateEnabled = model.DB, false
	config.SetLogConsumeEnabled(true)
	require.NoError(t, model.DB.AutoMigrate(&model.Log{}, &model.LiveSession{}, &model.AsyncTaskLogReceipt{}))
	env := &webrtcEnv{t: t, userID: 9801, tokenID: 9802, channelID: 9803, channelUUID: "018f0000-0000-7000-8000-000000009803",
		quota: quota, answer: webrtcAnswerAudio, createCode: http.StatusCreated}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, graceful.Drain(ctx))
		model.LOG_DB, config.BatchUpdateEnabled = previousLog, previousBatch
		config.SetLogConsumeEnabled(previousLogEnabled)
	})
	userUUID := "018f0000-0000-7000-8000-000000009801"
	tokenUUID := "018f0000-0000-7000-8000-000000009802"
	require.NoError(t, model.DB.Create(&model.User{Id: env.userID, UUID: userUUID, Username: "webrtc-user",
		Password: "hash", Status: model.UserStatusEnabled, Group: "default", Quota: quota}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: env.tokenID, UUID: tokenUUID, UserId: env.userID,
		UserUUID: &userUUID, Key: "webrtc-token-key", Name: "webrtc-token", Status: model.TokenStatusEnabled,
		ExpiredTime: -1, RemainQuota: quota}).Error)

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer webrtc-provider-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/live/sessions":
			env.creates.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			env.createdBody.Store(body)
			if env.createCode != http.StatusCreated {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(env.createCode)
				_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"invalid_sdp","message":"The SDP offer is invalid."}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			answer, _ := json.Marshal(env.answer)
			_, _ = fmt.Fprintf(w, `{"session":{"id":"live_webrtc_1"},"transport":{"type":"webrtc","sdp":%s}}`, answer)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/live/sessions/live_webrtc_1/attach":
			env.attaches.Add(1)
			if env.attachCode != 0 {
				w.WriteHeader(env.attachCode)
				return
			}
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
			if err := env.sideband(conn, env); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected provider call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)
	env.baseURL = provider.URL
	base := provider.URL
	channel := &model.Channel{Id: env.channelID, UUID: env.channelUUID, Type: channeltype.OpenAI, Name: "webrtc-channel",
		Status: model.ChannelStatusEnabled, Group: "default", Models: "gpt-live-1.2,gpt-6-sol", Key: "webrtc-provider-key", BaseURL: &base}
	require.NoError(t, model.DB.Create(channel).Error)
	require.NoError(t, model.DB.First(channel, env.channelID).Error)

	lg, err := glog.New(glog.WithName("webrtc-e2e"))
	require.NoError(t, err)
	env.gateway = gin.New()
	env.gateway.POST("/v1/live/sessions", func(c *gin.Context) {
		gmw.SetLogger(c, lg)
		c.Set(ctxkey.RequestId, fmt.Sprintf("webrtc-%d", time.Now().UnixNano()))
		c.Set(ctxkey.Id, env.userID)
		c.Set(ctxkey.UserUUID, userUUID)
		c.Set(ctxkey.Group, "default")
		c.Set(ctxkey.TokenId, env.tokenID)
		c.Set(ctxkey.TokenUUID, tokenUUID)
		c.Set(ctxkey.TokenName, "webrtc-token")
		c.Set(ctxkey.TokenQuota, quota)
		c.Set(ctxkey.TokenQuotaUnlimited, false)
		c.Set(ctxkey.Channel, channeltype.OpenAI)
		c.Set(ctxkey.Config, model.ChannelConfig{})
		c.Set(ctxkey.ChannelId, env.channelID)
		c.Set(ctxkey.ChannelUUID, env.channelUUID)
		c.Set(ctxkey.ChannelName, channel.Name)
		c.Set(ctxkey.ChannelModel, channel)
		c.Set(ctxkey.ChannelRatio, 1.0)
		routedBase := provider.URL
		if env.routedBaseURL != "" {
			routedBase = env.routedBaseURL
		}
		c.Set(ctxkey.BaseURL, routedBase)
		c.Set(ctxkey.RequestModel, "gpt-live-1.2")
		c.Request.Header.Set("Authorization", "Bearer webrtc-provider-key")
		RelayLiveWebRTCSession(c)
	})
	return env
}

// create posts a WebRTC creation request. Parameters: body is the JSON.
// Returns: the recorder.
func (e *webrtcEnv) create(body string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/live/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.gateway.ServeHTTP(w, req)
	return w
}

// awaitSession waits until the session row reaches state and returns the
// durable token used quota and user quota.
func (e *webrtcEnv) awaitSession(state string) (int64, int64) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		var row model.LiveSession
		if err := model.DB.Where("channel_id = ?", e.channelID).Order("created_at_ms desc").First(&row).Error; err != nil {
			return false
		}
		return row.State == state
	}, 30*time.Second, 20*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(e.t, graceful.Drain(ctx))
	require.NoError(e.t, model.WaitForBackgroundWorkers(ctx))
	var token model.Token
	var user model.User
	require.NoError(e.t, model.DB.First(&token, e.tokenID).Error)
	require.NoError(e.t, model.DB.First(&user, e.userID).Error)
	return token.UsedQuota, user.Quota
}

// sidebandFrames writes frames, optionally awaits session.close, then writes
// the final frames.
func sidebandFrames(before []string, awaitClose bool, after []string) func(*websocket.Conn, *webrtcEnv) error {
	return func(conn *websocket.Conn, env *webrtcEnv) error {
		for _, frame := range before {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				return err
			}
		}
		if awaitClose {
			for {
				_, message, err := conn.ReadMessage()
				if err != nil {
					return err
				}
				if strings.Contains(string(message), `"session.close"`) {
					env.closes.Add(1)
					break
				}
			}
		}
		for _, frame := range after {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				return err
			}
		}
		return nil
	}
}

const webrtcAudioRequest = `{"session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}},"transport":{"type":"webrtc","sdp":"v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\n"}}`

// TestGPTLiveWebRTCSessionSettlesExactly creates a session, checks the
// provider received the locked data channel and the default backend output
// limit, and settles the sideband receipts exactly: 70 active s + 20 paused s
// (32,500) plus a gpt-6-sol receipt (1,320) = 33,820 quota.
func TestGPTLiveWebRTCSessionSettlesExactly(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.sideband = sidebandFrames([]string{
		`{"type":"session.started","event_id":"e1","session":{"id":"live_webrtc_1","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`,
		`{"type":"session.delegation.created","event_id":"e2","delegation":{"target":"responses","response_id":"resp_1"}}`,
		`{"type":"response.event","event_id":"e3","event":{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":100}}}}`,
		`{"type":"session.closed","event_id":"e4","reason":"remote_hangup","usage":{"seconds":90,"active_seconds":70,"paused_seconds":20}}`,
	}, false, nil)
	w := env.create(webrtcAudioRequest)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"live_webrtc_1"`)
	require.Contains(t, w.Body.String(), "m=audio")

	used, userQuota := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, int64(33_820), used)
	require.Equal(t, env.quota-33_820, userQuota)

	body, _ := env.createdBody.Load().(map[string]any)
	session, _ := body["session"].(map[string]any)
	require.Equal(t, "gpt-live-1.2", session["model"])
	client, _ := session["client"].(map[string]any)
	channel, _ := client["data_channel"].(map[string]any)
	events, _ := channel["allowed_client_events"].([]any)
	require.NotEmpty(t, events)
	for _, event := range events {
		require.NotEqual(t, "session.update", event, "the browser must not change delegation")
	}
	delegation, _ := session["delegation"].(map[string]any)
	responses, _ := delegation["responses"].(map[string]any)
	require.EqualValues(t, 2048, responses["max_output_tokens"])
}

// TestGPTLiveWebRTCVideoUpperBound bills every active second of an accepted
// video session at the video rate: 60 s * $0.07/min = 35,000 quota.
func TestGPTLiveWebRTCVideoUpperBound(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.answer = webrtcAnswerVideo
	env.sideband = sidebandFrames([]string{
		`{"type":"session.started","session":{}}`,
		`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":60,"active_seconds":60,"paused_seconds":0}}`,
	}, false, nil)
	offer, _ := json.Marshal(webrtcOfferVideo)
	w := env.create(`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":` + string(offer) + `}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	used, _ := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, int64(35_000), used)
}

// TestGPTLiveWebRTCExhaustionClosesThroughSideband checks unfundable backend
// work closes the session through the sideband and keeps the reservation.
func TestGPTLiveWebRTCExhaustionClosesThroughSideband(t *testing.T) {
	env := newWebRTCEnv(t, 40_000)
	env.sideband = sidebandFrames([]string{
		`{"type":"session.started","session":{}}`,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_x"}}`,
	}, true, []string{`{"type":"session.closed","reason":"close_requested","usage":{"seconds":5,"active_seconds":5,"paused_seconds":0}}`})
	w := env.create(webrtcAudioRequest)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	used, _ := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, int64(1), env.closes.Load(), "the sideband asked the provider to close")
	require.Equal(t, int64(31_250), used, "the started backend call never reported usage")
}

// TestGPTLiveWebRTCProviderRefusalRefunds checks a provider refusal refunds
// the reservation and relays the provider's error without a session.
func TestGPTLiveWebRTCProviderRefusalRefunds(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.createCode = http.StatusBadRequest
	w := env.create(webrtcAudioRequest)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "The SDP offer is invalid.")
	used, userQuota := env.awaitSession(model.LiveSessionFailed)
	require.Zero(t, used)
	require.Equal(t, env.quota, userQuota)
	require.Zero(t, env.attaches.Load())
}

// TestGPTLiveWebRTCPolicyRefusalNeverCreates checks unbillable controls and
// SIP are refused before any provider call or reservation.
func TestGPTLiveWebRTCPolicyRefusalNeverCreates(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	for _, body := range []string{
		`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"sip","destination":"+15550100"}}`,
		`{"session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"web_search"}]}}},"transport":{"type":"webrtc","sdp":"v=0"}}`,
		`{"session":{"model":"gpt-live-1.2","triggers":[{"type":"x"}]},"transport":{"type":"webrtc","sdp":"v=0"}}`,
		`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":""}}`,
	} {
		w := env.create(body)
		require.Equal(t, http.StatusBadRequest, w.Code, body)
	}
	require.Zero(t, env.creates.Load())
	var token model.Token
	require.NoError(t, model.DB.First(&token, env.tokenID).Error)
	require.Zero(t, token.UsedQuota)
	require.Equal(t, env.quota, token.RemainQuota)
}

// TestGPTLiveWebRTCGoneSessionSettlesUpperBound checks a session the
// provider no longer knows is settled at the conservative floor.
func TestGPTLiveWebRTCGoneSessionSettlesUpperBound(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.attachCode = http.StatusNotFound
	w := env.create(webrtcAudioRequest)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	used, _ := env.awaitSession(model.LiveSessionSettled)
	require.GreaterOrEqual(t, env.attaches.Load(), int64(3))
	require.Equal(t, int64(31_250), used, "an unobserved end keeps at least the admission hold")
}

// TestGPTLiveWebRTCAdoptionAfterCrash simulates an owner that stopped: the
// row's lease expired, so recovery claims it, attaches the sideband and
// settles the final usage exactly against the persisted reservation.
func TestGPTLiveWebRTCAdoptionAfterCrash(t *testing.T) {
	const reserved int64 = 31_250
	env := newWebRTCEnv(t, 10_000_000)
	// The crashed owner had already debited the admission reservation.
	require.NoError(t, model.PreConsumeTokenQuota(context.Background(), env.tokenID, reserved))
	env.sideband = sidebandFrames([]string{
		`{"type":"session.usage.updated","usage":{"seconds":100,"active_seconds":100,"paused_seconds":0}}`,
		`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":120,"active_seconds":120,"paused_seconds":0}}`,
	}, false, nil)
	started := time.Now().UTC().Add(-2 * time.Minute)
	row := &model.LiveSession{UserID: env.userID, UserUUID: "018f0000-0000-7000-8000-000000009801", TokenID: env.tokenID,
		TokenUUID: "018f0000-0000-7000-8000-000000009802", TokenName: "webrtc-token", ChannelID: env.channelID,
		ChannelUUID: env.channelUUID, ChannelType: channeltype.OpenAI, Model: "gpt-live-1.2", OriginModel: "gpt-live-1.2",
		GroupRatio: 1, RequestID: "webrtc-adopt", StartedAtMs: started.UnixMilli(), InitialQuota: reserved, ReservedQuota: reserved,
		LeaseOwner: "live-crashed", LeaseUntilMs: time.Now().UTC().Add(-time.Second).UnixMilli()}
	require.NoError(t, model.CreateLiveSession(context.Background(), row))
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).
		Updates(map[string]any{"state": model.LiveSessionActive, "provider_session_id": "live_webrtc_1"}).Error)

	recoverLiveSessions(context.Background())
	used, userQuota := env.awaitSession(model.LiveSessionSettled)
	// 120 active s * $0.05/min = $0.10 = 50,000 quota in total.
	require.Equal(t, int64(50_000), used)
	require.Equal(t, env.quota-50_000, userQuota)
}

// TestGPTLiveWebRTCCrashDuringCreationKeepsHold checks a row whose provider
// answer was never recorded settles at the admission hold, not at elapsed
// wall-clock time: the browser never received an SDP answer.
func TestGPTLiveWebRTCCrashDuringCreationKeepsHold(t *testing.T) {
	const reserved int64 = 31_250
	env := newWebRTCEnv(t, 10_000_000)
	require.NoError(t, model.PreConsumeTokenQuota(context.Background(), env.tokenID, reserved))
	row := &model.LiveSession{UserID: env.userID, UserUUID: "018f0000-0000-7000-8000-000000009801", TokenID: env.tokenID,
		TokenUUID: "018f0000-0000-7000-8000-000000009802", ChannelID: env.channelID, ChannelUUID: env.channelUUID,
		ChannelType: channeltype.OpenAI, Model: "gpt-live-1.2", GroupRatio: 1, RequestID: "webrtc-creating",
		StartedAtMs: time.Now().UTC().Add(-3 * time.Hour).UnixMilli(), InitialQuota: reserved, ReservedQuota: reserved,
		LeaseOwner: "live-crashed", LeaseUntilMs: time.Now().UTC().Add(-time.Second).UnixMilli()}
	require.NoError(t, model.CreateLiveSession(context.Background(), row))
	recoverLiveSessions(context.Background())
	used, _ := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, reserved, used)
	require.Zero(t, env.attaches.Load())
}

// TestGPTLiveWebRTCShutdownDetachesThenAdopts simulates a deploy: the owning
// process shuts down mid-session, so its monitor checkpoints, releases the
// lease and leaves the session running; recovery (as the next process)
// adopts it, the replayed events are not double counted, and the final usage
// settles exactly once: 80 active s + a gpt-6-sol receipt = 33,333 + 1,320.
func TestGPTLiveWebRTCShutdownDetachesThenAdopts(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	lifecycle, stop := context.WithCancel(context.Background())
	SetLiveSessionLifecycleContext(lifecycle)
	t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
	receipt := `{"type":"response.event","event_id":"e3","event":{"type":"response.completed","response":{"id":"resp_1","model":"gpt-6-sol","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":100}}}}`
	firstAttachDone := make(chan struct{})
	env.sideband = func(conn *websocket.Conn, env *webrtcEnv) error {
		if env.attaches.Load() == 1 {
			for _, frame := range []string{
				`{"type":"session.started","event_id":"e1","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`,
				`{"type":"session.delegation.created","event_id":"e2","delegation":{"target":"responses","response_id":"resp_1"}}`,
				receipt,
				`{"type":"session.usage.updated","event_id":"e4","usage":{"seconds":30,"active_seconds":30}}`,
			} {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					return err
				}
			}
			// Hold the connection until the gateway detaches it.
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					close(firstAttachDone)
					return nil
				}
			}
		}
		// The adopting process: the provider replays the last events, then ends.
		for _, frame := range []string{receipt,
			`{"type":"session.closed","event_id":"e5","reason":"remote_hangup","usage":{"seconds":80,"active_seconds":80,"paused_seconds":0}}`} {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				return err
			}
		}
		return nil
	}
	w := env.create(webrtcAudioRequest)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var row model.LiveSession
	require.Eventually(t, func() bool {
		if err := model.DB.Where("channel_id = ?", env.channelID).First(&row).Error; err != nil {
			return false
		}
		return row.CommittedQuota > 0
	}, 10*time.Second, 20*time.Millisecond, "the backend receipt must be checkpointed")

	stop()
	select {
	case <-firstAttachDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the monitor did not detach on shutdown")
	}
	require.Eventually(t, func() bool {
		require.NoError(t, model.DB.First(&row, "id = ?", row.ID).Error)
		return row.LeaseUntilMs == 0
	}, 10*time.Second, 20*time.Millisecond, "shutdown releases the lease for immediate adoption")
	require.Equal(t, model.LiveSessionActive, row.State, "the session keeps running across the deploy")

	SetLiveSessionLifecycleContext(context.Background())
	recoverLiveSessions(context.Background())
	used, _ := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, int64(2), env.attaches.Load())
	// 80 s * $0.05/60 = 33,333.33 quota plus the 1,320-quota receipt, rounded once.
	require.Equal(t, int64(34_654), used)
}

func TestGPTLiveWebRTCActivationFailureDoesNotReturnSDP(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.sideband = sidebandFrames([]string{`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":2,"active_seconds":2,"paused_seconds":0}}`}, false, nil)
	require.NoError(t, model.DB.Exec(`CREATE TRIGGER fail_live_activation BEFORE UPDATE OF state ON live_sessions WHEN NEW.state='active' BEGIN SELECT RAISE(ABORT,'injected activation failure'); END`).Error)
	w := env.create(webrtcAudioRequest)
	require.NotEqual(t, http.StatusCreated, w.Code, "an unactivated session must not hand out its SDP")
	require.NotContains(t, w.Body.String(), "live_webrtc_1")
}

func TestGPTLiveWebRTCWalletTransactionFailureIsRecoverable(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	// Session admission happens before the provider sideband. The injected failure
	// affects the settlement's user-wallet delta only, not the initial hold.
	env.sideband = func(conn *websocket.Conn, env *webrtcEnv) error {
		if err := model.DB.Exec(`CREATE TRIGGER fail_live_wallet BEFORE UPDATE OF quota ON users BEGIN SELECT RAISE(ABORT,'injected settlement failure'); END`).Error; err != nil {
			return err
		}
		return sidebandFrames([]string{`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":120,"active_seconds":120,"paused_seconds":0}}`}, false, nil)(conn, env)
	}
	w := env.create(webrtcAudioRequest)
	require.Equal(t, http.StatusCreated, w.Code)
	var row model.LiveSession
	require.Eventually(t, func() bool {
		var stored model.LiveSession
		if err := model.DB.Where("channel_id = ?", env.channelID).Take(&stored).Error; err != nil {
			return false
		}
		row = stored
		return stored.State == model.LiveSessionSettling || stored.State == model.LiveSessionSettled
	}, 10*time.Second, 20*time.Millisecond)
	require.Never(t, func() bool {
		var stored model.LiveSession
		if err := model.DB.Where("id = ?", row.ID).Take(&stored).Error; err != nil {
			return false
		}
		return stored.State == model.LiveSessionSettled
	}, 500*time.Millisecond, 20*time.Millisecond, "a failed wallet transaction must remain recoverable")
	require.Equal(t, model.LiveSessionSettling, row.State)
	require.NoError(t, model.DB.Exec("DROP TRIGGER fail_live_wallet").Error)
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).Update("lease_until_ms", 0).Error)
	recoverLiveSessions(context.Background())
	used, userQuota := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, int64(50_000), used)
	require.Equal(t, env.quota-50_000, userQuota)
}

func TestGPTLiveWebRTCRecoveryProcessesPartialClaimBatch(t *testing.T) {
	const reserved int64 = 31250
	env := newWebRTCEnv(t, 10_000_000)
	now := time.Now().UTC()
	old := newLiveSessionOwner()
	makeRow := func(offset time.Duration) *model.LiveSession {
		require.NoError(t, model.PreConsumeTokenQuota(context.Background(), env.tokenID, reserved))
		row := &model.LiveSession{UserID: env.userID, TokenID: env.tokenID, ChannelID: env.channelID, ChannelUUID: env.channelUUID, ChannelType: channeltype.OpenAI, Model: "gpt-live-1.2", OriginModel: "gpt-live-1.2", GroupRatio: 1, StartedAtMs: now.Add(-time.Minute).UnixMilli(), InitialQuota: reserved, ReservedQuota: reserved, LeaseOwner: old, LeaseUntilMs: now.Add(offset).UnixMilli()}
		require.NoError(t, model.CreateLiveSession(context.Background(), row))
		return row
	}
	first := makeRow(-2 * time.Second)
	second := makeRow(-time.Second)
	require.NoError(t, model.DB.Exec(fmt.Sprintf(`CREATE TRIGGER fail_second_claim BEFORE UPDATE OF lease_owner ON live_sessions WHEN OLD.id='%s' BEGIN SELECT RAISE(ABORT,'injected second claim failure'); END`, second.ID)).Error)
	recoverLiveSessions(context.Background())
	a, err := model.GetLiveSession(context.Background(), first.ID)
	require.NoError(t, err)
	require.Equal(t, model.LiveSessionSettled, a.State)
	require.NotEqual(t, old, a.LeaseOwner)
	b, err := model.GetLiveSession(context.Background(), second.ID)
	require.NoError(t, err)
	require.Equal(t, model.LiveSessionCreating, b.State)
	require.Equal(t, old, b.LeaseOwner)
}

func TestGPTLiveWebRTCDrainIsBoundedWhenProviderIgnoresClose(t *testing.T) {
	env := newWebRTCEnv(t, 40_000)
	lifecycle, stop := context.WithCancel(context.Background())
	SetLiveSessionLifecycleContext(lifecycle)
	t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
	env.sideband = func(conn *websocket.Conn, env *webrtcEnv) error {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.started","session":{}}`)); err != nil {
			return err
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_drain"}}`)); err != nil {
			return err
		}
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return nil
			}
			if strings.Contains(string(msg), "session.close") {
				env.closes.Add(1)
			}
		}
	}
	start := time.Now()
	w := env.create(webrtcAudioRequest)
	require.Equal(t, http.StatusCreated, w.Code)
	used, _ := env.awaitSession(model.LiveSessionSettled)
	require.GreaterOrEqual(t, used, int64(31250))
	require.Equal(t, int64(1), env.closes.Load())
	require.Less(t, time.Since(start), 25*time.Second)
}
