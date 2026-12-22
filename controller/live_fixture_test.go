package controller

import (
	"cmp"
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

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/providerlink"
)

// Prices used by the expected amounts below, in quota (500,000 per USD):
//   - gpt-live-1.2: $0.05/min active, $0.02/min paused, $0.07/min with video.
//   - gpt-6-sol: 1 per input token, 0.1 cached, 1.25 written, 5 per output token.
const (
	liveTestModel = "gpt-live-1.2"
	liveTestQuota = int64(10_000_000)
	// liveTestDurationHold funds 60 s of lookahead and 15 s of initialization.
	liveTestDurationHold = int64(31_250)
	// liveTestCallEstimate is one gpt-6-sol call without a receipt: 131,072 written
	// input tokens and the default 2,048 output tokens.
	liveTestCallEstimate = int64(131_072*5/4 + 2_048*5)
	// liveTestWarmUp is the hidden backend warm-up of a gpt-6-sol session without
	// instructions and tools: 512 input tokens and 29 for its 71-byte configuration.
	// liveTestStatedWarmUp knows only the 21 bytes that liveStarted states, and
	// liveTestSearchWarmUp adds the web_search tool.
	liveTestWarmUp       = int64(512 + 29)
	liveTestStatedWarmUp = int64(512 + 9)
	liveTestSearchWarmUp = int64(512 + 42 + 4_096)
	liveTestUserUUID     = "018f0000-0000-7000-8000-000000009701"
	liveTestTokenUUID    = "018f0000-0000-7000-8000-000000009702"
	liveTestChannelUUID  = "018f0000-0000-7000-8000-000000009703"
	liveTestProviderKey  = "live-test-provider-key"
	// liveTestOtherKey belongs to a provider project that knows no session.
	liveTestOtherKey  = "live-test-other-key"
	liveTestSessionID = "live_test_1"
)

// liveScript plays the provider side of one socket.
type liveScript func(conn *websocket.Conn, env *liveEnv) error

// liveEnv runs the production GPT-Live handlers, engine and recovery against a
// loopback provider and an isolated SQLite wallet.
type liveEnv struct {
	t         *testing.T
	userID    int
	tokenID   int
	channelID int
	quota     int64
	group     float64
	gatewayWS string
	gateway   string
	logger    glog.Logger
	provider  *httptest.Server
	handlers  sync.WaitGroup

	// primary and sideband script the provider's sockets; answer, createCode and
	// attachCode its HTTP answers, and receipts its stored responses.
	primary    liveScript
	sideband   liveScript
	answer     string
	createCode int
	create     http.HandlerFunc
	attachCode atomic.Int64
	receipts   sync.Map
	// other answers every provider path without a built-in script.
	other http.HandlerFunc

	// channelGone means that the session's channel no longer exists, so no channel
	// counter may move.
	channelGone bool
	// allowed is the token's model allow-list and mapping the channel's.
	allowed string
	mapping map[string]string
	// routedBaseURL and routed replace what routing selected, as an instance does whose
	// channel cache is older than the stored channel.
	routedBaseURL string
	routed        func(c *gin.Context)

	dials, creates, attaches, closes, lookups, strangers atomic.Int64
	// received is the last session.start frame or creation body.
	received atomic.Value
}

// useFastLiveTimings shortens the engine for one test. Parameters: t owns cleanup and
// change adjusts the shortened values. Returns: none.
func useFastLiveTimings(t *testing.T, change ...func(*liveEngineTimings)) {
	t.Helper()
	timings := defaultLiveEngineTimings()
	timings.Heartbeat, timings.SettleRetry, timings.ReceiptRecovery = 40*time.Millisecond, 20*time.Millisecond, 500*time.Millisecond
	timings.Sideband = openai.LiveSidebandTimings{BackoffMin: 10 * time.Millisecond, BackoffMax: 40 * time.Millisecond,
		SettleIn: 100 * time.Millisecond, CloseRetry: 80 * time.Millisecond, AbandonAfter: 400 * time.Millisecond,
		Link: providerlink.Timings{Ping: 50 * time.Millisecond, Silence: 300 * time.Millisecond, Unproven: 300 * time.Millisecond}}
	timings.Link = timings.Sideband.Link
	// The bounds of a call are generous, so that a loaded machine reconnects within the allowed
	// gap. Tests about a bound shorten it.
	timings.Call.Unseen, timings.Call.Opening, timings.Call.Handover = 5*time.Second, 5*time.Second, 400*time.Millisecond
	timings.Call.Sideband = openai.RealtimeCallTimings{BackoffMin: 10 * time.Millisecond, BackoffMax: 40 * time.Millisecond,
		SettleIn: 10 * time.Second, Patience: 10 * time.Second, Drain: 100 * time.Millisecond,
		Link: providerlink.Timings{Ping: 50 * time.Millisecond, Silence: 10 * time.Second, Unproven: 10 * time.Second}}
	for _, apply := range change {
		apply(&timings)
	}
	previous := liveTimings.Swap(&timings)
	t.Cleanup(func() { liveTimings.Store(previous) })
}

// newLiveEnv provisions the wallet, the channel and the loopback provider. Parameters:
// t owns cleanup and quota seeds the user and the finite token. Returns: the fixture.
func newLiveEnv(t *testing.T, quota int64) *liveEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	setupTokenAuthListModelsEnv(t)
	sqlDB, err := model.DB.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	previousLog, previousBatch, previousLogEnabled := model.LOG_DB, config.BatchUpdateEnabled, config.IsLogConsumeEnabled()
	model.LOG_DB, config.BatchUpdateEnabled = model.DB, false
	config.SetLogConsumeEnabled(true)
	require.NoError(t, model.DB.AutoMigrate(&model.Log{}, &model.AsyncTaskLogReceipt{}, &model.LiveSession{}, &model.LiveConnection{}, &model.LiveWebhook{}))
	env := &liveEnv{t: t, userID: 9701, tokenID: 9702, channelID: 9703, quota: quota, group: 1,
		answer: webrtcAnswerAudio, createCode: http.StatusCreated}
	t.Cleanup(func() {
		env.handlers.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, model.WaitForBackgroundWorkers(ctx))
		require.NoError(t, graceful.Drain(ctx))
		model.LOG_DB, config.BatchUpdateEnabled = previousLog, previousBatch
		config.SetLogConsumeEnabled(previousLogEnabled)
	})
	userUUID := liveTestUserUUID
	require.NoError(t, model.DB.Create(&model.User{Id: env.userID, UUID: userUUID, Username: "live-user",
		Password: "hash", Status: model.UserStatusEnabled, Group: "default", Quota: quota}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: env.tokenID, UUID: liveTestTokenUUID, UserId: env.userID,
		UserUUID: &userUUID, Key: "live-token-key", Name: "live-token", Status: model.TokenStatusEnabled,
		ExpiredTime: -1, RemainQuota: quota}).Error)
	env.provider = httptest.NewServer(http.HandlerFunc(env.serveProvider))
	t.Cleanup(env.provider.Close)
	base := env.provider.URL
	env.addChannel(env.channelID, liveTestChannelUUID, liveTestProviderKey, 1, base)

	env.logger, err = glog.New(glog.WithName("live-e2e"))
	require.NoError(t, err)
	engine := gin.New()
	serve := func(handler gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			env.handlers.Add(1)
			defer env.handlers.Done()
			gmw.SetLogger(c, env.logger)
			env.bindCaller(c)
			if c.Param("session_id")+c.Param("connection_id") == "" {
				env.bindChannel(c)
			} else {
				// These routes run without Distribute, exactly as in the relay router.
				middleware.BindUserGroup()(c)
			}
			handler(c)
		}
	}
	engine.GET("/v1/live/sessions", serve(RelayLiveSession))
	engine.POST("/v1/live/sessions", serve(RelayLiveCreateSession))
	engine.POST("/v1/live/connections", serve(RelayLiveConnect))
	engine.POST("/v1/live/connections/:connection_id", serve(RelayLiveRefreshConnection))
	engine.POST("/v1/live/webhooks/:channel_uuid", func(c *gin.Context) { gmw.SetLogger(c, env.logger); RelayLiveWebhook(c) })
	owned := engine.Group("/v1/live/sessions/:session_id")
	owned.GET("/attach", serve(RelayLiveAttach))
	owned.GET("/content", serve(RelayLiveContent))
	owned.GET("/fork", serve(RelayLiveForkWebSocket))
	owned.POST("/fork", serve(RelayLiveFork))
	owned.POST("/accept", serve(RelayLiveAccept))
	owned.POST("/reject", serve(RelayLiveReject))
	owned.POST("/refer", serve(RelayLiveRefer))
	owned.POST("/hangup", serve(RelayLiveHangup))
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	env.gateway = gateway.URL
	env.gatewayWS = "ws" + strings.TrimPrefix(gateway.URL, "http") + "/v1/live/sessions"
	return env
}

// addChannel stores an enabled GPT-Live channel with its abilities. Parameters: id,
// uuid, key and priority describe it and base is its provider URL.
func (e *liveEnv) addChannel(id int, uuid, key string, priority int64, base string) {
	e.t.Helper()
	channel := &model.Channel{Id: id, UUID: uuid, Type: channeltype.OpenAI, Name: "live-channel", Priority: &priority,
		Status: model.ChannelStatusEnabled, Group: "default", BaseURL: &base, Key: key,
		Models: liveTestModel + ",gpt-6-sol,gpt-6.1-terra,gpt-6-luna,alias-sol"}
	require.NoError(e.t, model.DB.Create(channel).Error)
	require.NoError(e.t, channel.AddAbilities())
	// The list of a group's models is cached for the process, so another test's may still be
	// there.
	model.InvalidateChannelModelCachesWithContext(context.Background(), "default")
}

// bindCaller publishes the values TokenAuth sets. The X-Test-User header names another
// user.
func (e *liveEnv) bindCaller(c *gin.Context) {
	userID := e.userID
	if other := c.GetHeader("X-Test-User"); other != "" {
		_, err := fmt.Sscan(other, &userID)
		require.NoError(e.t, err)
	}
	c.Set(ctxkey.RequestId, fmt.Sprintf("live-%d", time.Now().UnixNano()))
	c.Set(ctxkey.Id, userID)
	c.Set(ctxkey.UserUUID, liveTestUserUUID)
	c.Set(ctxkey.Username, "live-user")
	c.Set(ctxkey.TokenId, e.tokenID)
	c.Set(ctxkey.TokenUUID, liveTestTokenUUID)
	c.Set(ctxkey.TokenName, "live-token")
	c.Set(ctxkey.TokenQuota, e.quota)
	c.Set(ctxkey.TokenQuotaUnlimited, false)
	if e.allowed != "" {
		c.Set(ctxkey.AvailableModels, e.allowed)
	}
}

// bindChannel publishes the values Distribute sets for a routed request.
func (e *liveEnv) bindChannel(c *gin.Context) {
	c.Set(ctxkey.Group, "default")
	channel := &model.Channel{}
	require.NoError(e.t, model.DB.First(channel, e.channelID).Error)
	c.Set(ctxkey.Channel, channeltype.OpenAI)
	c.Set(ctxkey.Config, model.ChannelConfig{})
	c.Set(ctxkey.ChannelId, e.channelID)
	c.Set(ctxkey.ChannelUUID, liveTestChannelUUID)
	c.Set(ctxkey.ChannelName, channel.Name)
	c.Set(ctxkey.ChannelModel, channel)
	c.Set(ctxkey.ChannelRatio, e.group)
	c.Set(ctxkey.ChannelUpstreamRevision, channel.UpstreamRevision)
	c.Set(ctxkey.BaseURL, cmp.Or(e.routedBaseURL, e.provider.URL))
	c.Set(ctxkey.RequestModel, liveTestModel)
	if e.mapping != nil {
		c.Set(ctxkey.ModelMapping, e.mapping)
	}
	c.Request.Header.Set("Authorization", "Bearer "+liveTestProviderKey)
	if e.routed != nil {
		e.routed(c)
	}
}

// serveProvider is the loopback GPT-Live provider.
func (e *liveEnv) serveProvider(w http.ResponseWriter, r *http.Request) {
	if key := r.Header.Get("Authorization"); key == "Bearer "+liveTestOtherKey {
		// Another provider project knows none of the sessions.
		e.strangers.Add(1)
		w.WriteHeader(http.StatusNotFound)
		return
	} else if key != "Bearer "+liveTestProviderKey {
		e.t.Errorf("provider call %s %s without the channel credential", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	play := func(script liveScript, first bool) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			e.t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
		if first {
			_, message, err := conn.ReadMessage()
			if err != nil {
				e.t.Error(errors.Wrap(err, "provider read session.start"))
				return
			}
			e.received.Store(string(message))
		}
		if err := script(conn, e); err != nil {
			e.t.Error(err)
		}
	}
	switch path := r.URL.Path; {
	case r.Method == http.MethodGet && path == "/v1/live/sessions":
		e.dials.Add(1)
		if r.URL.RawQuery != "" {
			e.t.Errorf("unexpected provider handshake query %q", r.URL.RawQuery)
		}
		play(e.primary, true)
	case r.Method == http.MethodPost && path == "/v1/live/sessions":
		e.creates.Add(1)
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			e.t.Error(err)
		}
		e.received.Store(string(body))
		if e.create != nil {
			e.create(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(e.createCode)
		if e.createCode != http.StatusCreated {
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"invalid_sdp","message":"The SDP offer is invalid."}}`))
			return
		}
		answer, _ := json.Marshal(e.answer)
		_, _ = fmt.Fprintf(w, `{"session":{"id":%q},"transport":{"type":"webrtc","sdp":%s}}`, liveTestSessionID, answer)
	case r.Method == http.MethodGet && path == "/v1/live/sessions/"+liveTestSessionID+"/attach":
		e.attaches.Add(1)
		if code := e.attachCode.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		play(e.sideband, false)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/responses/"):
		e.lookups.Add(1)
		stored, ok := e.receipts.Load(strings.TrimPrefix(path, "/v1/responses/"))
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(stored.(string)))
	case e.other != nil:
		e.other(w, r)
	default:
		e.t.Errorf("unexpected provider call %s %s", r.Method, path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// dial opens a client WebSocket and sends its first frame. Parameters: start is the
// frame. Returns: the client socket.
func (e *liveEnv) dial(start string) *websocket.Conn {
	e.t.Helper()
	return e.dialPath("", start)
}

// dialPath opens a client WebSocket below the session collection and sends its first
// frame. Parameters: path is the suffix and start the frame, empty for none. Returns:
// the client socket.
func (e *liveEnv) dialPath(path, start string) *websocket.Conn {
	e.t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial(e.gatewayWS+path, nil)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	require.NoError(e.t, err)
	e.t.Cleanup(func() { _ = conn.Close() })
	require.NoError(e.t, conn.SetReadDeadline(time.Now().Add(time.Minute)))
	if start != "" {
		require.NoError(e.t, conn.WriteMessage(websocket.TextMessage, []byte(start)))
	}
	return conn
}

// post creates a WebRTC session. Parameters: body is the JSON request. Returns: the
// status and the response body.
func (e *liveEnv) post(body string) (int, string) {
	e.t.Helper()
	return e.call(http.MethodPost, "", body, 0)
}

// call sends one HTTP request below the session collection. Parameters: method, path
// and body describe it and user overrides the caller when positive. Returns: the
// status and the response body.
func (e *liveEnv) call(method, path, body string, user int) (int, string) {
	e.t.Helper()
	request, err := http.NewRequest(method, e.gateway+"/v1/live/sessions"+path, strings.NewReader(body))
	require.NoError(e.t, err)
	request.Header.Set("Content-Type", "application/json")
	if user > 0 {
		request.Header.Set("X-Test-User", fmt.Sprint(user))
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(e.t, err)
	defer response.Body.Close()
	raw, err := openai.ReadLiveResponse(response)
	require.NoError(e.t, err)
	return response.StatusCode, string(raw)
}

// play writes frames, waits for session.close when wait is set, then writes the rest.
// Parameters: before and after are provider frames. Returns: the script.
func play(before []string, wait bool, after ...string) liveScript {
	return func(conn *websocket.Conn, env *liveEnv) error {
		if err := writeFrames(conn, before...); err != nil {
			return err
		}
		if wait {
			if err := env.awaitClose(conn); err != nil {
				return err
			}
		}
		return writeFrames(conn, after...)
	}
}

// writeFrames sends each frame to the peer.
func writeFrames(conn *websocket.Conn, frames ...string) error {
	for _, frame := range frames {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			return errors.Wrap(err, "write provider frame")
		}
	}
	return nil
}

// awaitClose reads provider-side frames until session.close.
func (e *liveEnv) awaitClose(conn *websocket.Conn) error {
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			return errors.Wrap(err, "provider waiting for session.close")
		}
		if strings.Contains(string(message), `"session.close"`) {
			e.closes.Add(1)
			return nil
		}
	}
}

// readUntilClose collects client-visible event types until the gateway closes.
// Parameters: conn is the client. Returns: event types and the close error.
func readUntilClose(conn *websocket.Conn) ([]string, *websocket.CloseError) {
	var types []string
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			var closeErr *websocket.CloseError
			errors.As(err, &closeErr)
			return types, closeErr
		}
		var event struct {
			Type  string `json:"type"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(message, &event) != nil {
			continue
		}
		if event.Type == "error" {
			event.Type += ":" + event.Error.Code
		}
		types = append(types, event.Type)
	}
}

// row returns the newest session row. It takes no parameters.
func (e *liveEnv) row() model.LiveSession {
	e.t.Helper()
	var row model.LiveSession
	require.NoError(e.t, model.DB.Where("channel_id = ?", e.channelID).Order("created_at_ms desc").First(&row).Error)
	return row
}

// awaitRow waits until the newest session satisfies ready and returns it.
func (e *liveEnv) awaitRow(what string, ready func(model.LiveSession) bool) model.LiveSession {
	e.t.Helper()
	var row model.LiveSession
	require.Eventually(e.t, func() bool {
		return model.DB.Where("channel_id = ?", e.channelID).Order("created_at_ms desc").First(&row).Error == nil && ready(row)
	}, 20*time.Second, 5*time.Millisecond, what)
	return row
}

// settled waits for the newest session's terminal state and checks that every durable
// money column agrees with its charge: user, token, channel and consume log.
// Parameters: state is the expected terminal state. Returns: the charge and the row.
func (e *liveEnv) settled(state string) (int64, model.LiveSession) {
	e.t.Helper()
	row := e.awaitRow("the session must settle", func(row model.LiveSession) bool {
		return (row.State == model.LiveSessionSettled || row.State == model.LiveSessionFailed) && row.LogRecorded
	})
	require.Equal(e.t, state, row.State)
	e.requireWallet(row.FinalQuota)
	var log model.Log
	require.NoError(e.t, model.LOG_DB.First(&log, row.ProvisionalLogID).Error)
	require.EqualValues(e.t, row.FinalQuota, log.Quota, "the consume log shows the charge")
	require.NotContains(e.t, log.Content, "[provisional]")
	return row.FinalQuota, row
}

// requireWallet checks the payer's balances after a total charge.
func (e *liveEnv) requireWallet(used int64) {
	e.t.Helper()
	var user model.User
	var token model.Token
	var channel model.Channel
	require.NoError(e.t, model.DB.First(&user, e.userID).Error)
	require.NoError(e.t, model.DB.First(&token, e.tokenID).Error)
	require.NoError(e.t, model.DB.First(&channel, e.channelID).Error)
	require.Equal(e.t, e.quota-used, user.Quota, "user balance")
	require.Equal(e.t, e.quota-used, token.RemainQuota, "token balance")
	require.Equal(e.t, used, token.UsedQuota, "token usage")
	require.Equal(e.t, used, user.UsedQuota, "user usage")
	if e.channelGone {
		used = 0
	}
	require.Equal(e.t, used, channel.UsedQuota, "channel usage")
}

// seed stores a session as a stopped owner left it, with its reservation debited.
// Parameters: change adjusts the row before it is inserted, and state is its final
// row state. Returns: the stored row.
func (e *liveEnv) seed(state string, change func(*model.LiveSession)) model.LiveSession {
	e.t.Helper()
	now := time.Now().UTC()
	logID := model.RecordProvisionalConsumeLog(context.Background(), &model.Log{UserId: e.userID, ChannelId: e.channelID,
		ModelName: liveTestModel, TokenName: "live-token"}, liveTestDurationHold)
	row := &model.LiveSession{UserID: e.userID, UserUUID: liveTestUserUUID, TokenID: e.tokenID, TokenUUID: liveTestTokenUUID,
		TokenName: "live-token", ChannelID: e.channelID, ChannelUUID: liveTestChannelUUID, ChannelType: channeltype.OpenAI,
		Model: liveTestModel, OriginModel: liveTestModel, GroupRatio: 1, RequestID: "live-seeded", StartedAtMs: now.UnixMilli(),
		InitialQuota: liveTestDurationHold, LeaseOwner: "live-stopped", LeaseUntilMs: now.Add(time.Minute).UnixMilli(),
		Transport: model.LiveTransportWebRTC, ProvisionalLogID: logID}
	change(row)
	leaseUntil, updated, ledger := row.LeaseUntilMs, row.UpdatedAtMs, row.LedgerState
	if leaseUntil > now.UnixMilli() {
		leaseUntil = now.Add(-time.Millisecond).UnixMilli()
	}
	if updated == 0 {
		updated = now.UnixMilli()
	}
	row.LeaseUntilMs = now.Add(time.Minute).UnixMilli()
	if !json.Valid([]byte(ledger)) {
		row.LedgerState = ""
	}
	require.NoError(e.t, model.ReserveLiveSession(context.Background(), row))
	require.NoError(e.t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).UpdateColumns(map[string]any{
		"state": state, "lease_until_ms": leaseUntil, "vouched_until_ms": leaseUntil, "updated_at_ms": updated, "ledger_state": ledger}).Error)
	return e.row()
}

// failWrites makes writes to a table fail while enabled. Parameters: table names it
// and match selects the statements by their assigned columns (nil matches all).
// Returns: the switch, initially on, and the number of refused statements.
func (e *liveEnv) failWrites(table string, match func(map[string]any) bool) (*atomic.Bool, *atomic.Int64) {
	e.t.Helper()
	enabled, refused := &atomic.Bool{}, &atomic.Int64{}
	enabled.Store(true)
	name := fmt.Sprintf("live_test_fail_%s_%d", table, time.Now().UnixNano())
	db := model.DB
	require.NoError(e.t, db.Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		if !enabled.Load() || tx.Statement.Table != table {
			return
		}
		values, _ := tx.Statement.Dest.(map[string]any)
		if match != nil && !match(values) {
			return
		}
		refused.Add(1)
		_ = tx.AddError(errors.New("injected write failure"))
	}))
	e.t.Cleanup(func() { _ = db.Callback().Update().Remove(name) })
	return enabled, refused
}
