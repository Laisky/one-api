package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// Fixture of the resumption tests: each account starts with this quota.
const (
	liveResumeQuota   = 1_000_000
	liveInvalidHandle = "gemini_live_invalid_setup: setup.sessionResumption.handle is not valid for this key and model, or has expired"
	liveChannelGone   = "gemini_live_resumption_channel_unavailable"
)

// liveResumeProvider is one Google project: it accepts the credentials of one channel,
// answers every text with a turn and offers a new handle after it.
type liveResumeProvider struct {
	mu     sync.Mutex
	dials  int
	setups []string
	// reserved is the quota held for the account when each client frame arrived.
	reserved []int64
	refuse   bool
	channel  int
}

// serveHTTP plays the provider. Parameters: w and r are the handshake.
func (p *liveResumeProvider) serveHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.dials++
	refuse := p.refuse
	p.mu.Unlock()
	if refuse || r.Header.Get("X-Goog-Api-Key") != "project-"+strconv.Itoa(p.channel) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	_, setup, err := conn.ReadMessage()
	if err != nil {
		return // The caller continues on another channel.
	}
	p.mu.Lock()
	p.setups = append(p.setups, string(setup))
	p.mu.Unlock()
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"setupComplete":{}}`))
	for n := 1; ; n++ {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		var user model.User
		_ = model.DB.Select("quota").First(&user, 1).Error
		p.mu.Lock()
		p.reserved = append(p.reserved, liveResumeQuota-user.Quota)
		p.mu.Unlock()
		// The turn read 40,000 tokens and wrote 10,000, so the next one reads 50,000.
		for _, frame := range [][]byte{liveSays, liveReceiptFrame(40_000, 0, 0, 10_000, 0, 0),
			fmt.Appendf(nil, `{"sessionResumptionUpdate":{"newHandle":"google-secret-%d-%d","resumable":true,"lastConsumedClientMessageIndex":"%d"}}`, p.channel, n, n)} {
			if conn.WriteMessage(websocket.TextMessage, frame) != nil {
				return
			}
		}
	}
}

// snapshot returns copies of what the provider saw.
func (p *liveResumeProvider) snapshot() (int, []string, []int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dials, append([]string(nil), p.setups...), append([]int64(nil), p.reserved...)
}

// liveResumeEnv is a gateway with two accounts, three keys and two Google channels.
type liveResumeEnv struct {
	t         *testing.T
	gateway   string
	providers map[int]*liveResumeProvider
	handlers  sync.WaitGroup
	requests  int
}

// liveResumeCall is who connects: key 1 and 2 belong to account 1 and key 3 to account
// 2. channel is what ordinary routing selected.
type liveResumeCall struct {
	key, channel          int
	model, allowed, group string
	pinned                int
}

// newLiveResumeEnv seeds the ledger and starts the sockets. Parameters: t owns them.
func newLiveResumeEnv(t *testing.T) *liveResumeEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	setupTokenAuthListModelsEnv(t)
	sqlDB, err := model.DB.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	previousLog, previousBatch, previousCache := model.LOG_DB, config.BatchUpdateEnabled, config.MemoryCacheEnabled
	previousLogEnabled := config.IsLogConsumeEnabled()
	model.LOG_DB, config.BatchUpdateEnabled, config.MemoryCacheEnabled = model.DB, false, false
	config.SetLogConsumeEnabled(true)
	require.NoError(t, model.DB.AutoMigrate(&model.Log{}))
	env := &liveResumeEnv{t: t, providers: map[int]*liveResumeProvider{}}
	t.Cleanup(func() {
		env.settle()
		model.LOG_DB, config.BatchUpdateEnabled, config.MemoryCacheEnabled = previousLog, previousBatch, previousCache
		config.SetLogConsumeEnabled(previousLogEnabled)
	})
	for user := 1; user <= 2; user++ {
		require.NoError(t, model.DB.Create(&model.User{Id: user, Username: fmt.Sprintf("resume-%d", user), Password: "hash",
			Status: model.UserStatusEnabled, Group: "default", Quota: liveResumeQuota, AccessToken: fmt.Sprintf("access-%d", user), AffCode: strconv.Itoa(user)}).Error)
	}
	for key, user := range map[int]int{1: 1, 2: 1, 3: 2} {
		require.NoError(t, model.DB.Create(&model.Token{Id: key, UserId: user, Key: fmt.Sprintf("resume-key-%d", key),
			Status: model.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: liveResumeQuota}).Error)
	}
	for _, id := range []int{11, 12} {
		provider := &liveResumeProvider{channel: id}
		server := httptest.NewServer(http.HandlerFunc(provider.serveHTTP))
		t.Cleanup(server.Close)
		env.providers[id] = provider
		channel := &model.Channel{Id: id, UUID: fmt.Sprintf("018f0000-0000-7000-8000-0000000000%d", id), Type: channeltype.Gemini,
			Name: "project", Key: "project-" + strconv.Itoa(id), BaseURL: &server.URL, Status: model.ChannelStatusEnabled,
			Group: "default", Models: liveBudgetModel}
		require.NoError(t, model.DB.Create(channel).Error)
		require.NoError(t, channel.AddAbilities())
	}
	engine := gin.New()
	engine.GET("/v1/realtime", func(c *gin.Context) {
		env.handlers.Add(1)
		defer env.handlers.Done()
		var call struct {
			Key, Channel, Pinned, User int
			Model, Allowed, Group      string
		}
		require.NoError(t, json.Unmarshal([]byte(c.Query("call")), &call))
		c.Set(ctxkey.RequestId, c.Query("id"))
		c.Set(ctxkey.Id, call.User)
		c.Set(ctxkey.Group, call.Group)
		c.Set(ctxkey.TokenId, call.Key)
		c.Set(ctxkey.TokenQuota, int64(liveResumeQuota))
		c.Set(ctxkey.RequestModel, call.Model)
		if call.Allowed != "" {
			c.Set(ctxkey.AvailableModels, call.Allowed)
		}
		if call.Pinned != 0 {
			c.Set(ctxkey.SpecificChannelId, call.Pinned)
		}
		channel, err := model.GetChannelById(call.Channel, true)
		require.NoError(t, err)
		middleware.SetupContextForSelectedChannel(c, channel, call.Model)
		RelayRealtime(c)
	})
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	env.gateway = "ws" + strings.TrimPrefix(gateway.URL, "http") + "/v1/realtime"
	return env
}

// settle waits for all sessions and their detached billing. Parameters: none.
func (e *liveResumeEnv) settle() {
	e.t.Helper()
	e.handlers.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(e.t, graceful.Drain(ctx))
}

// dial connects and sends a setup with a resumption configuration. Parameters: call is
// who connects and resumption the raw sessionResumption object. Returns: the socket and
// the request ID.
func (e *liveResumeEnv) dial(call liveResumeCall, resumption string) (*websocket.Conn, string) {
	e.t.Helper()
	if call.model == "" {
		call.model = liveBudgetModel
	}
	if call.group == "" {
		call.group = "default"
	}
	user := 1
	if call.key == 3 {
		user = 2
	}
	e.requests++
	id := fmt.Sprintf("resume-%d", e.requests)
	raw, err := json.Marshal(map[string]any{"Key": call.key, "User": user, "Channel": call.channel, "Pinned": call.pinned,
		"Model": call.model, "Allowed": call.allowed, "Group": call.group})
	require.NoError(e.t, err)
	request, err := http.NewRequest(http.MethodGet, e.gateway, nil)
	require.NoError(e.t, err)
	query := request.URL.Query()
	query.Set("call", string(raw))
	query.Set("id", id)
	conn, _, err := websocket.DefaultDialer.Dial(e.gateway+"?"+query.Encode(), nil)
	require.NoError(e.t, err)
	e.t.Cleanup(func() { _ = conn.Close() })
	require.NoError(e.t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	require.NoError(e.t, conn.WriteMessage(websocket.TextMessage, []byte(`{"setup":{"sessionResumption":`+resumption+`}}`)))
	return conn, id
}

// turn completes one turn. Parameters: conn is an acknowledged socket. Returns: the
// handle that the caller received after it.
func (e *liveResumeEnv) turn(conn *websocket.Conn) string {
	e.t.Helper()
	require.NoError(e.t, conn.WriteMessage(websocket.TextMessage, []byte(liveTextInput("hello"))))
	for {
		_, data, err := conn.ReadMessage()
		require.NoError(e.t, err)
		require.NotContains(e.t, string(data), "google-secret", "Google's handle never leaves the gateway")
		var frame struct {
			Update *struct {
				Handle    string `json:"newHandle"`
				Resumable bool   `json:"resumable"`
				Index     string `json:"lastConsumedClientMessageIndex"`
			} `json:"sessionResumptionUpdate"`
		}
		require.NoError(e.t, json.Unmarshal(data, &frame))
		if frame.Update != nil {
			require.True(e.t, frame.Update.Resumable)
			require.NotEmpty(e.t, frame.Update.Index, "other fields stay")
			return frame.Update.Handle
		}
	}
}

// ready reads the acknowledgement of a setup. Parameters: conn is the socket.
func (e *liveResumeEnv) ready(conn *websocket.Conn) {
	e.t.Helper()
	_, ack, err := conn.ReadMessage()
	require.NoError(e.t, err)
	require.JSONEq(e.t, `{"setupComplete":{}}`, string(ack))
}

// handle runs one session of key 1 on a channel to its end. Parameters: channel serves
// it. Returns: its handle.
func (e *liveResumeEnv) handle(channel int) string {
	e.t.Helper()
	conn, _ := e.dial(liveResumeCall{key: 1, channel: channel}, `{}`)
	e.ready(conn)
	handle := e.turn(conn)
	require.Equal(e.t, "", awaitClose(conn, 10*time.Millisecond))
	_ = conn.Close()
	e.settle()
	return handle
}

// quota returns the balance of an account. Parameters: user is its ID.
func (e *liveResumeEnv) quota(user int) int64 {
	e.t.Helper()
	var row model.User
	require.NoError(e.t, model.DB.First(&row, user).Error)
	return row.Quota
}

// liveResumeTurnQuota is the charge of one turn: 40,000 text input tokens at 0.375 and
// 10,000 text output tokens at 2.25.
const liveResumeTurnQuota = 15_000 + 22_500

// liveResumption returns a resumption object with a handle.
func liveResumption(handle string) string { return `{"handle":"` + handle + `","transparent":true}` }

// TestGeminiLiveResumesItsOwnSession reconnects with the handle of a session. Google gets
// its own handle back, and the first turn is funded for the conversation that the gateway
// never saw on this connection.
func TestGeminiLiveResumesItsOwnSession(t *testing.T) {
	env := newLiveResumeEnv(t)
	handle := env.handle(11)
	require.EqualValues(t, liveResumeQuota-liveResumeTurnQuota, env.quota(1))

	conn, _ := env.dial(liveResumeCall{key: 1, channel: 11}, liveResumption(handle))
	env.ready(conn)
	require.NotEqual(t, handle, env.turn(conn))
	require.Equal(t, "", awaitClose(conn, 10*time.Millisecond))
	env.settle()
	require.EqualValues(t, liveResumeQuota-2*liveResumeTurnQuota, env.quota(1), "a resumed session pays its own receipts")
	_, setups, reserved := env.providers[11].snapshot()
	require.Len(t, setups, 2)
	require.JSONEq(t, `{"setup":{"model":"models/`+liveBudgetModel+`","generationConfig":{"responseModalities":["AUDIO"]},"sessionResumption":{"handle":"google-secret-11-1","transparent":true}}}`, setups[1])
	// The second turn may read 50,000 tokens at the dearest input rate of 1.5 and write
	// 3,000 at 6, on top of the first session's charge.
	require.GreaterOrEqual(t, reserved[1], int64(liveResumeTurnQuota+75_000+18_000))
	require.Less(t, reserved[0], int64(75_000), "a new session reserves no history")
	require.Zero(t, env.providers[12].dials)
}

// TestGeminiLiveUnaffordableHistoryIsRefused leaves the account unable to pay for the
// conversation that it wants to continue. The turn never reaches Google.
func TestGeminiLiveUnaffordableHistoryIsRefused(t *testing.T) {
	env := newLiveResumeEnv(t)
	handle := env.handle(11)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = 1").Update("quota", 60_000).Error)
	conn, _ := env.dial(liveResumeCall{key: 1, channel: 11}, liveResumption(handle))
	env.ready(conn)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(liveTextInput("hello"))))
	require.Equal(t, liveQuotaCloseReason, awaitClose(conn, 5*time.Second))
	env.settle()
	_, _, reserved := env.providers[11].snapshot()
	require.Len(t, reserved, 1, "only the first session's turn ran")
	require.EqualValues(t, 60_000, env.quota(1))
}

// TestGeminiLiveHandleBelongsToItsOwner tries a handle as somebody else, changed, or as
// Google issued it. Every try fails alike, before the provider sees a setup and without a
// charge.
func TestGeminiLiveHandleBelongsToItsOwner(t *testing.T) {
	env := newLiveResumeEnv(t)
	handle := env.handle(11)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = 11").Update("models", liveBudgetModel+",other").Error)
	flipped := []byte(handle)
	flipped[len(flipped)-5] ^= 1
	for name, tc := range map[string]struct {
		call   liveResumeCall
		handle string
	}{
		"another account":                {liveResumeCall{key: 3, channel: 11}, handle},
		"another key of the account":     {liveResumeCall{key: 2, channel: 11}, handle},
		"another account, other channel": {liveResumeCall{key: 3, channel: 12}, handle},
		"changed":                        {liveResumeCall{key: 1, channel: 11}, string(flipped)},
		"google's own handle":            {liveResumeCall{key: 1, channel: 11}, "google-secret-11-1"},
		"truncated":                      {liveResumeCall{key: 1, channel: 11}, handle[:20]},
	} {
		t.Run(name, func(t *testing.T) {
			before := [2]int64{env.quota(1), env.quota(2)}
			conn, _ := env.dial(tc.call, liveResumption(tc.handle))
			require.Equal(t, liveInvalidHandle[:min(len(liveInvalidHandle), 123)], awaitClose(conn, 5*time.Second))
			env.settle()
			_, setups, _ := env.providers[11].snapshot()
			require.Len(t, setups, 1, "only the owner's first setup")
			_, setups, _ = env.providers[12].snapshot()
			require.Empty(t, setups)
			require.Equal(t, before, [2]int64{env.quota(1), env.quota(2)})
		})
	}
}

// TestGeminiLiveFollowsItsSessionToAnotherChannel lets ordinary routing select channel 12
// for a session of channel 11. The first attempt is refunded without a charged log entry,
// and the session continues at channel 11, where it is billed once.
func TestGeminiLiveFollowsItsSessionToAnotherChannel(t *testing.T) {
	env := newLiveResumeEnv(t)
	handle := env.handle(11)
	conn, id := env.dial(liveResumeCall{key: 1, channel: 12}, liveResumption(handle))
	env.ready(conn)
	env.turn(conn)
	require.Equal(t, "", awaitClose(conn, 10*time.Millisecond))
	env.settle()
	dials, setups, _ := env.providers[12].snapshot()
	require.Equal(t, 1, dials)
	require.Empty(t, setups, "the wrong project never sees the setup or the handle")
	dials, setups, _ = env.providers[11].snapshot()
	require.Equal(t, 2, dials)
	require.Contains(t, setups[1], `"handle":"google-secret-11-1"`)
	require.EqualValues(t, liveResumeQuota-2*liveResumeTurnQuota, env.quota(1))
	var key model.Token
	require.NoError(t, model.DB.First(&key, 1).Error)
	require.EqualValues(t, liveResumeQuota-2*liveResumeTurnQuota, key.RemainQuota)

	var rows []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Order("id").Find(&rows).Error)
	charged := map[int]int{}
	for _, row := range rows {
		charged[row.ChannelId] += row.Quota
	}
	require.Equal(t, map[int]int{11: liveResumeTurnQuota, 12: 0}, charged, "rows: %+v", rows)
}

// TestGeminiLiveFollowReusesTheSameBalance gives the account the money for one admission
// reservation of 22,500 and slows its refund down. The second attempt must wait for it.
func TestGeminiLiveFollowReusesTheSameBalance(t *testing.T) {
	env := newLiveResumeEnv(t)
	handle := env.handle(11)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = 1").Update("quota", 30_000).Error)
	require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register("test:slow_refund", func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" {
			time.Sleep(100 * time.Millisecond)
		}
	}))
	conn, _ := env.dial(liveResumeCall{key: 1, channel: 12}, liveResumption(handle))
	env.ready(conn)
	require.Equal(t, "", awaitClose(conn, 10*time.Millisecond))
	env.settle()
	require.EqualValues(t, 30_000, env.quota(1))
}

// TestGeminiLiveFollowKeepsRoutingRules removes the caller's right to use the channel of
// the session. The connection ends, nothing is charged and no provider gets the setup.
func TestGeminiLiveFollowKeepsRoutingRules(t *testing.T) {
	set := func(column string, value any) func(*testing.T) {
		return func(t *testing.T) {
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = 11").Update(column, value).Error)
		}
	}
	none := func(*testing.T) {}
	for name, tc := range map[string]struct {
		change func(*testing.T)
		call   liveResumeCall
		dials  int
	}{
		"channel disabled":            {change: set("status", model.ChannelStatusManuallyDisabled)},
		"channel replaced":            {change: set("uuid", "018f0000-0000-7000-8000-0000000000ff")},
		"model removed":               {change: set("models", "other")},
		"endpoint removed":            {change: set("config", `{"supported_endpoints":["chat_completions"]}`)},
		"group without the channel":   {change: none, call: liveResumeCall{group: "vip"}},
		"model outside the key":       {change: none, call: liveResumeCall{allowed: "other"}},
		"key pinned to another":       {change: none, call: liveResumeCall{pinned: 12}},
		"ability suspended":           {change: func(t *testing.T) { suspendLiveAbility(t, 11) }},
		"provider refuses connection": {change: none, dials: 1},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLiveResumeEnv(t)
			handle := env.handle(11)
			tc.change(t)
			if tc.dials > 0 {
				env.providers[11].mu.Lock()
				env.providers[11].refuse = true
				env.providers[11].mu.Unlock()
			}
			call := tc.call
			call.key, call.channel = 1, 12
			conn, id := env.dial(call, liveResumption(handle))
			require.Equal(t, liveChannelGone, awaitClose(conn, 10*time.Second))
			env.settle()
			dials, setups, _ := env.providers[11].snapshot()
			require.Equal(t, 1+tc.dials, dials, "the session's channel is tried at most once")
			require.Len(t, setups, 1)
			dials, setups, _ = env.providers[12].snapshot()
			require.Equal(t, 1, dials)
			require.Empty(t, setups)
			require.EqualValues(t, liveResumeQuota-liveResumeTurnQuota, env.quota(1), "every reservation is refunded")
			var charged int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", id).Select("COALESCE(SUM(quota),0)").Scan(&charged).Error)
			require.Zero(t, charged)
		})
	}
}

// suspendLiveAbility puts a channel on cooldown for the test model. Parameters: channel
// is its ID.
func suspendLiveAbility(t *testing.T, channel int) {
	t.Helper()
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", channel).
		Update("suspend_until", time.Now().UTC().Add(time.Hour)).Error)
}
