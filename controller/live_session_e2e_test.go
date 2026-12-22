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

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// openaiLiveFundingInterval is the production funding tick period.
const openaiLiveFundingInterval = openai.LiveFundingInterval

// gptLiveE2EModel is the bundled GPT-Live model: $0.05/min active and
// $0.02/min paused, i.e. 0.05/60*500000 and 0.02/60*500000 quota per second.
const gptLiveE2EModel = "gpt-live-1.2"

// gptLiveE2EEnv runs the production RelayLiveSession handler against a
// loopback GPT-Live provider and an isolated SQLite quota ledger.
type gptLiveE2EEnv struct {
	t        *testing.T
	userID   int
	tokenID  int
	gateway  string
	handlers sync.WaitGroup
	dials    atomic.Int64
	// started is the first frame the provider read.
	startMu sync.Mutex
	started []byte
	closeRx atomic.Int64
}

// gptLiveServe scripts one provider session after it read session.start.
type gptLiveServe func(conn *websocket.Conn, env *gptLiveE2EEnv) error

// newGPTLiveE2EEnv provisions the ledger and both sockets. Parameters: t owns
// cleanup, quota seeds the user and finite token, serve scripts the provider.
// Returns: the fixture.
func newGPTLiveE2EEnv(t *testing.T, quota int64, serve gptLiveServe) *gptLiveE2EEnv {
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
	require.NoError(t, model.DB.AutoMigrate(&model.Log{}))
	env := &gptLiveE2EEnv{t: t, userID: 9701, tokenID: 9702}
	channelID := 9703
	t.Cleanup(func() {
		env.handlers.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, graceful.Drain(ctx))
		model.LOG_DB, config.BatchUpdateEnabled = previousLog, previousBatch
		config.SetLogConsumeEnabled(previousLogEnabled)
	})
	userUUID := "018f0000-0000-7000-8000-000000009701"
	tokenUUID := "018f0000-0000-7000-8000-000000009702"
	channelUUID := "018f0000-0000-7000-8000-000000009703"
	require.NoError(t, model.DB.Create(&model.User{Id: env.userID, UUID: userUUID, Username: "gpt-live-user",
		Password: "hash", Status: model.UserStatusEnabled, Group: "default", Quota: quota}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: env.tokenID, UUID: tokenUUID, UserId: env.userID,
		UserUUID: &userUUID, Key: "gpt-live-token-key", Name: "gpt-live-token", Status: model.TokenStatusEnabled,
		ExpiredTime: -1, RemainQuota: quota}).Error)
	channel := &model.Channel{Id: channelID, UUID: channelUUID, Type: channeltype.OpenAI, Name: "gpt-live-channel",
		Status: model.ChannelStatusEnabled, Group: "default", Models: gptLiveE2EModel + ",gpt-6-sol"}
	require.NoError(t, model.DB.Create(channel).Error)
	require.NoError(t, model.DB.First(channel, channelID).Error)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gpt-live-provider-key" || r.URL.Path != "/v1/live/sessions" || r.URL.RawQuery != "" {
			t.Errorf("unexpected provider handshake path=%q query=%q", r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		env.dials.Add(1)
		_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
		_, first, err := conn.ReadMessage()
		if err != nil {
			t.Error(errors.Wrap(err, "provider read session.start"))
			return
		}
		env.startMu.Lock()
		env.started = first
		env.startMu.Unlock()
		if err := serve(conn, env); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)

	logger, err := glog.New(glog.WithName("gpt-live-e2e"))
	require.NoError(t, err)
	engine := gin.New()
	engine.GET("/v1/live/sessions", func(c *gin.Context) {
		env.handlers.Add(1)
		defer env.handlers.Done()
		gmw.SetLogger(c, logger)
		// The values TokenAuth and Distribute publish for a routed session.
		c.Set(ctxkey.RequestId, fmt.Sprintf("gpt-live-%d", time.Now().UnixNano()))
		c.Set(ctxkey.Id, env.userID)
		c.Set(ctxkey.UserUUID, userUUID)
		c.Set(ctxkey.Group, "default")
		c.Set(ctxkey.TokenId, env.tokenID)
		c.Set(ctxkey.TokenUUID, tokenUUID)
		c.Set(ctxkey.TokenName, "gpt-live-token")
		c.Set(ctxkey.TokenQuota, quota)
		c.Set(ctxkey.TokenQuotaUnlimited, false)
		c.Set(ctxkey.Channel, channeltype.OpenAI)
		c.Set(ctxkey.Config, model.ChannelConfig{})
		c.Set(ctxkey.ChannelId, channelID)
		c.Set(ctxkey.ChannelUUID, channelUUID)
		c.Set(ctxkey.ChannelName, channel.Name)
		c.Set(ctxkey.ChannelModel, channel)
		c.Set(ctxkey.ChannelRatio, 1.0)
		c.Set(ctxkey.BaseURL, upstream.URL)
		c.Request.Header.Set("Authorization", "Bearer gpt-live-provider-key")
		c.Set(ctxkey.RequestModel, gptLiveE2EModel)
		RelayLiveSession(c)
	})
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	env.gateway = "ws" + strings.TrimPrefix(gateway.URL, "http") + "/v1/live/sessions"
	return env
}

// dial opens a client session and sends start. Parameters: start is the first
// frame. Returns: the client socket.
func (e *gptLiveE2EEnv) dial(start string) *websocket.Conn {
	e.t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial(e.gateway, nil)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	require.NoError(e.t, err)
	e.t.Cleanup(func() { _ = conn.Close() })
	require.NoError(e.t, conn.SetReadDeadline(time.Now().Add(time.Minute)))
	require.NoError(e.t, conn.WriteMessage(websocket.TextMessage, []byte(start)))
	return conn
}

// readUntilClose collects client-visible event types until the gateway closes.
// Parameters: conn is the client. Returns: event types and the close error.
func readUntilClose(conn *websocket.Conn) ([]string, *websocket.CloseError) {
	var types []string
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				return types, closeErr
			}
			return types, nil
		}
		var event struct {
			Type  string `json:"type"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(message, &event) == nil {
			if event.Type == "error" {
				types = append(types, "error:"+event.Error.Code)
			} else {
				types = append(types, event.Type)
			}
		}
	}
}

// settle waits for handlers and detached billing, then returns the durable
// user quota and token used quota.
func (e *gptLiveE2EEnv) settle() (int64, int64) {
	e.t.Helper()
	done := make(chan struct{})
	go func() { e.handlers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(45 * time.Second):
		e.t.Fatal("GPT-Live handlers did not finish")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(e.t, graceful.Drain(ctx))
	var user model.User
	var token model.Token
	require.NoError(e.t, model.DB.First(&user, e.userID).Error)
	require.NoError(e.t, model.DB.First(&token, e.tokenID).Error)
	return user.Quota, token.UsedQuota
}

// writeFrames sends each frame to the provider-side socket.
func writeFrames(conn *websocket.Conn, frames ...string) error {
	for _, frame := range frames {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			return errors.Wrap(err, "write provider frame")
		}
	}
	return nil
}

// awaitSessionClose reads provider-side frames until session.close.
func (e *gptLiveE2EEnv) awaitSessionClose(conn *websocket.Conn) error {
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			return errors.Wrap(err, "provider waiting for session.close")
		}
		if strings.Contains(string(message), `"session.close"`) {
			e.closeRx.Add(1)
			return nil
		}
	}
}

// TestGPTLiveSessionSettlesDurationAndBackendExactly drives a complete session
// with a delegated backend receipt and checks the exact durable charge:
// 70 active s + 20 paused s = 32,500 quota, plus gpt-6-sol 800 uncached and
// 200 cached input and 100 output tokens = 1,320 quota.
func TestGPTLiveSessionSettlesDurationAndBackendExactly(t *testing.T) {
	const quota int64 = 10_000_000
	env := newGPTLiveE2EEnv(t, quota, func(conn *websocket.Conn, env *gptLiveE2EEnv) error {
		if err := writeFrames(conn,
			`{"type":"session.started","session":{"id":"live_1","model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`,
			`{"type":"session.usage.updated","usage":{"seconds":30,"active_seconds":30,"paused_seconds":0}}`,
			`{"type":"session.delegation.created","delegation":{"id":"del_1","target":"responses","response_id":"resp_1"}}`,
			`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.completed","response":{"id":"resp_1","output":[],"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":100,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":1100}}}}`,
		); err != nil {
			return err
		}
		if err := env.awaitSessionClose(conn); err != nil {
			return err
		}
		return writeFrames(conn, `{"type":"session.closed","reason":"close_requested","usage":{"seconds":90,"active_seconds":70,"paused_seconds":20}}`)
	})
	client := env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}}}}`)
	for i := 0; i < 4; i++ {
		_, _, err := client.ReadMessage()
		require.NoError(t, err)
	}
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.close"}`)))
	types, closeErr := readUntilClose(client)
	require.Contains(t, types, "session.closed")
	require.NotNil(t, closeErr)
	require.Equal(t, websocket.CloseNormalClosure, closeErr.Code)

	userQuota, used := env.settle()
	require.Equal(t, int64(33_820), used)
	require.Equal(t, quota-33_820, userQuota)
	env.startMu.Lock()
	started := string(env.started)
	env.startMu.Unlock()
	require.Contains(t, started, `"model":"gpt-live-1.2"`)
	require.Contains(t, started, `"max_output_tokens":2048`, "the default backend output limit is applied")
}

// TestGPTLiveSessionStopsWhenBudgetExhausted checks that unfundable backend
// work stops the session gracefully and settles the conservative estimate.
func TestGPTLiveSessionStopsWhenBudgetExhausted(t *testing.T) {
	// Enough for the admission reservation (75 s = 31,250 quota), not for a
	// delegated backend estimate.
	const quota int64 = 40_000
	env := newGPTLiveE2EEnv(t, quota, func(conn *websocket.Conn, env *gptLiveE2EEnv) error {
		if err := writeFrames(conn,
			`{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`,
			`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_x"}}`,
		); err != nil {
			return err
		}
		if err := env.awaitSessionClose(conn); err != nil {
			return err
		}
		return writeFrames(conn, `{"type":"session.closed","reason":"close_requested","usage":{"seconds":5,"active_seconds":5,"paused_seconds":0}}`)
	})
	began := time.Now()
	client := env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`)
	types, closeErr := readUntilClose(client)
	// The delegation itself must trigger the refusal, well before the first
	// periodic funding tick could stop the session for elapsed time.
	require.Less(t, time.Since(began), openaiLiveFundingInterval/2)
	require.Contains(t, types, "error:insufficient_quota")
	require.Contains(t, types, "session.closed", "final usage is still relayed during the drain")
	require.NotNil(t, closeErr)
	require.Equal(t, websocket.ClosePolicyViolation, closeErr.Code)
	_, used := env.settle()
	require.Equal(t, int64(1), env.closeRx.Load(), "the provider was asked to close")
	// The started backend call never reported usage: the reservation is kept.
	require.Equal(t, int64(31_250), used)
}

// TestGPTLiveSessionMissingFinalUsageKeepsEstimate checks that an upstream
// that disappears without session.closed never settles below the funded floor.
func TestGPTLiveSessionMissingFinalUsageKeepsEstimate(t *testing.T) {
	const quota int64 = 10_000_000
	env := newGPTLiveE2EEnv(t, quota, func(conn *websocket.Conn, env *gptLiveE2EEnv) error {
		return writeFrames(conn,
			`{"type":"session.started","session":{}}`,
			`{"type":"session.usage.updated","usage":{"seconds":3}}`,
		)
	})
	client := env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2"}}`)
	_, _ = readUntilClose(client)
	_, used := env.settle()
	require.Equal(t, int64(31_250), used, "missing final usage keeps the admission floor, never the stale 3 s snapshot")
}

// TestGPTLiveSessionProviderRefusalIsFree checks that a provider refusal
// before session.started bills nothing.
func TestGPTLiveSessionProviderRefusalIsFree(t *testing.T) {
	const quota int64 = 10_000_000
	env := newGPTLiveE2EEnv(t, quota, func(conn *websocket.Conn, env *gptLiveE2EEnv) error {
		return writeFrames(conn, `{"type":"error","error":{"type":"invalid_request_error","code":"unknown_parameter","message":"bad"}}`)
	})
	client := env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2","speech_eagerness":"bogus"}}`)
	types, _ := readUntilClose(client)
	require.Contains(t, types, "error:unknown_parameter")
	userQuota, used := env.settle()
	require.Zero(t, used)
	require.Equal(t, quota, userQuota)
}

// TestGPTLiveSessionPolicyRefusalNeverDials checks that unbillable controls
// are refused before any provider connection or reservation.
func TestGPTLiveSessionPolicyRefusalNeverDials(t *testing.T) {
	const quota int64 = 10_000_000
	env := newGPTLiveE2EEnv(t, quota, func(conn *websocket.Conn, env *gptLiveE2EEnv) error { return nil })
	for _, start := range []string{
		`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"web_search"}]}}}}`,
		`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"no-such-backend"}}}}`,
		`{"type":"session.update","session":{}}`,
		`{"type":"session.start","session":{"model":"gpt-realtime-2.1"}}`,
	} {
		client := env.dial(start)
		types, closeErr := readUntilClose(client)
		require.Len(t, types, 1, start)
		require.True(t, strings.HasPrefix(types[0], "error:"), start)
		require.NotNil(t, closeErr, start)
		require.Equal(t, websocket.ClosePolicyViolation, closeErr.Code, start)
	}
	userQuota, used := env.settle()
	require.Zero(t, env.dials.Load())
	require.Zero(t, used)
	require.Equal(t, quota, userQuota)
}
