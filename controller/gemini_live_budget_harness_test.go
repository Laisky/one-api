package controller

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// liveBudgetModel is the documented Developer API Live model whose bundled
// prices are $0.75/M text input, $3/M audio input, $4.50/M text output and
// $12/M audio output, i.e. 0.375, 1.5, 2.25 and 6 quota per token.
const liveBudgetModel = "gemini-3.8-live"

// liveBudgetTextQuotaPerToken is the published text input price in quota.
const liveBudgetTextQuotaPerToken = 0.375

// liveBudgetEnv is one end-to-end Live billing fixture: the production RelayRealtime handler, a
// loopback Google upstream and an isolated SQLite quota ledger.
type liveBudgetEnv struct {
	t        *testing.T
	options  liveBudgetOptions
	gateway  string
	logs     *observer.ObservedLogs
	handlers sync.WaitGroup
	requests atomic.Int64
	// dials counts the provider's WebSocket upgrades and setups the setup frames that it read,
	// of which setup is the last.
	dials, setups atomic.Int64
	setup         atomic.Value

	// mu guards what record collected.
	mu     sync.Mutex
	frames []liveProviderFrame
	errs   []error
}

// liveProviderFrame is one client frame the provider read, with the quota that the user and the
// token had already been debited when it arrived.
type liveProviderFrame struct {
	Kind                  string
	JSON                  string
	UserDebit, TokenDebit int64
}

// liveBudgetServe scripts one provider session after setupComplete. Returns: an error for fixture
// violations.
type liveBudgetServe func(conn *websocket.Conn) error

// liveBudgetOptions describes the account, the channel and the provider of an environment.
type liveBudgetOptions struct {
	// Balance is what the user and the token have. UserQuota and TokenQuota replace it, and
	// Unlimited gives the token no limit of its own.
	Balance, UserQuota, TokenQuota int64
	Unlimited                      bool
	// Debt is what the tool uses that one provider frame proves may cost beyond the balance.
	Debt int64
	// FileBacked stores the ledger in a fresh SQLite file for the test.
	FileBacked bool
	// Group is the group ratio, 1 by default, and Free makes it zero.
	Group float64
	Free  bool
	// Vertex selects the Vertex AI OAuth backend with explicit channel prices.
	Vertex bool
	// Model is the channel's model, liveBudgetModel by default, and Alias the name under which
	// the caller asks for it.
	Model, Alias string
	// Entry is the channel's model_configs entry for Model as raw persisted JSON, so that a test
	// can tell an omitted price from an explicit zero. NoEntry leaves the channel without any.
	Entry   string
	NoEntry bool
	// Tooling is the channel's tool whitelist and prices.
	Tooling *model.ChannelToolingConfig
	// Script maps a count of client frames to the provider frames that follow the last of them,
	// and a positive Final ends the provider's side after that many client frames. Both apply to
	// a provider without a function of its own.
	Script map[int][]string
	Final  int
}

// newLiveBudgetEnv provisions the ledger and both sockets. Parameters: t owns cleanup, opts
// describes the environment and serve plays every provider session; nil records the client's
// frames and answers them with the script of opts. Returns: a fixture whose gateway runs the
// unmodified production RelayRealtime handler.
func newLiveBudgetEnv(t *testing.T, opts liveBudgetOptions, serve liveBudgetServe) *liveBudgetEnv {
	t.Helper()
	opts.Model = cmp.Or(opts.Model, liveBudgetModel)
	opts.UserQuota, opts.TokenQuota = cmp.Or(opts.UserQuota, opts.Balance), cmp.Or(opts.TokenQuota, opts.Balance)
	opts.Group = cmp.Or(opts.Group, 1)
	if opts.Free {
		opts.Group = 0
	}
	modelName, name := opts.Model, cmp.Or(opts.Alias, opts.Model)
	env := &liveBudgetEnv{t: t, options: opts}
	if serve == nil {
		serve = env.play
	}
	dsn := ":memory:"
	if opts.FileBacked {
		dsn = filepath.Join(t.TempDir(), "billing.sqlite")
	}
	useLiveLedger(t, dsn, env.handlers.Wait)
	seedLiveWallet(t, opts.UserQuota, opts.TokenQuota, opts.Unlimited)
	channelType := channeltype.Gemini
	if opts.Vertex {
		channelType = channeltype.VertextAI
	}
	channel := &model.Channel{Id: liveTestChannelID, UUID: liveTestChannelUUID, Type: channelType, Name: "live-budget-channel",
		Status: model.ChannelStatusEnabled, Group: "default", Models: modelName}
	if opts.Tooling != nil {
		require.NoError(t, channel.SetToolingConfig(opts.Tooling))
	}
	channelConfig := model.ChannelConfig{}
	switch {
	case opts.NoEntry:
	case opts.Entry != "":
		raw := fmt.Sprintf(`{%q:%s}`, modelName, opts.Entry)
		channel.ModelConfigs = &raw
	case opts.Vertex || modelName != liveBudgetModel:
		// Vertex and operator-configured models require explicit channel prices.
		require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{modelName: vertexLivePrices()}))
	}
	if opts.Vertex {
		channelConfig = model.ChannelConfig{VertexAIProjectID: "operator-project", Region: "europe-west4",
			VertexAIADC: `{"type":"service_account","client_email":"fixture@example.invalid"}`}
		cacheKey := fmt.Sprintf("vertexai-token-%d", channel.Id)
		vertexai.Cache.Set(cacheKey, "vertex-fixture-token", time.Hour)
		t.Cleanup(func() { vertexai.Cache.Delete(cacheKey) })
	}
	require.NoError(t, model.DB.Create(channel).Error)
	require.NoError(t, model.DB.First(channel, channel.Id).Error)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credential := r.Header.Get("X-Goog-Api-Key") == "live-budget-provider-key"
		if opts.Vertex {
			credential = r.Header.Get("Authorization") == "Bearer vertex-fixture-token" && r.Header.Get("X-Goog-Api-Key") == "" && r.URL.RawQuery == "" &&
				r.URL.Path == "/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent"
		}
		if !credential {
			t.Error("provider credential was not forwarded")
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
		if err := conn.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Error(err)
			return
		}
		_, setup, err := conn.ReadMessage()
		if err != nil {
			// The gateway may refuse a setup it cannot price before forwarding it.
			return
		}
		env.setup.Store(string(setup))
		env.setups.Add(1)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"setupComplete":{}}`)); err != nil {
			t.Error(errors.Wrap(err, "acknowledge provider setup"))
			return
		}
		if err := serve(conn); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)

	core, observed := observer.New(zapcore.DebugLevel)
	requestLogger, err := glog.New(glog.WithName("live-budget"), glog.WithLevel(glog.LevelDebug),
		glog.WithZapOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core })))
	require.NoError(t, err)
	env.logs = observed
	engine := gin.New()
	engine.GET("/v1/realtime", func(c *gin.Context) {
		env.handlers.Add(1)
		defer env.handlers.Done()
		gmw.SetLogger(c, requestLogger)
		// These are the values TokenAuth and Distribute publish in production.
		c.Request.Header.Set("Authorization", "Bearer live-budget-provider-key")
		c.Set(ctxkey.RequestId, fmt.Sprintf("live-budget-%d", env.requests.Add(1)))
		c.Set(ctxkey.Id, liveTestUserID)
		c.Set(ctxkey.UserUUID, liveTestUserUUID)
		c.Set(ctxkey.Group, "default")
		c.Set(ctxkey.TokenId, liveTestTokenID)
		c.Set(ctxkey.TokenUUID, liveTestTokenUUID)
		c.Set(ctxkey.TokenName, "live-token")
		c.Set(ctxkey.TokenQuota, opts.TokenQuota)
		c.Set(ctxkey.TokenQuotaUnlimited, opts.Unlimited)
		c.Set(ctxkey.Channel, channelType)
		c.Set(ctxkey.Config, channelConfig)
		c.Set(ctxkey.ChannelId, channel.Id)
		c.Set(ctxkey.ChannelUUID, channel.UUID)
		c.Set(ctxkey.ChannelName, channel.Name)
		c.Set(ctxkey.ChannelModel, channel)
		c.Set(ctxkey.ChannelRatio, opts.Group)
		c.Set(ctxkey.BaseURL, upstream.URL)
		c.Set(ctxkey.RequestModel, name)
		if opts.Alias != "" {
			c.Set(ctxkey.ModelMapping, map[string]string{name: modelName})
		}
		RelayRealtime(c)
	})
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	env.gateway = "ws" + strings.TrimPrefix(gateway.URL, "http") + "/v1/realtime?model=" + name
	return env
}

// play answers the client's frames with the script of the environment. Returns: nil, also when the
// gateway ends the session.
func (e *liveBudgetEnv) play(conn *websocket.Conn) error {
	for n := 1; e.record(conn) == nil && writeFrames(conn, e.options.Script[n]...) == nil && n != e.options.Final; n++ {
	}
	return nil
}

// record reads one client frame with the durable reservation in force on its arrival. Returns:
// the read error when the gateway ended the session; ledger errors are kept for received.
func (e *liveBudgetEnv) record(conn *websocket.Conn) error {
	_, data, err := conn.ReadMessage()
	if err != nil {
		return errors.WithStack(err)
	}
	var user model.User
	var token model.Token
	// One transaction reads both balances, because the gateway may already be extending the
	// reservation for the caller's next frame.
	ledgerErr := model.DB.Transaction(func(tx *gorm.DB) error {
		return errors.Join(tx.Select("quota").First(&user, liveTestUserID).Error, tx.Select("remain_quota").First(&token, liveTestTokenID).Error)
	})
	e.mu.Lock()
	defer e.mu.Unlock()
	if ledgerErr != nil {
		e.errs = append(e.errs, errors.Wrapf(ledgerErr, "read ledger on frame %d", len(e.frames)+1))
	}
	e.frames = append(e.frames, liveProviderFrame{Kind: liveFrameKind(data), JSON: string(data),
		UserDebit: e.options.UserQuota - user.Quota, TokenDebit: e.options.TokenQuota - token.RemainQuota})
	return nil
}

// received returns the client frames that the provider recorded.
func (e *liveBudgetEnv) received() []liveProviderFrame {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	require.Empty(e.t, e.errs)
	return slices.Clone(e.frames)
}

// kinds returns the kinds of those frames.
func (e *liveBudgetEnv) kinds() []string {
	e.t.Helper()
	kinds := []string{}
	for _, frame := range e.received() {
		kinds = append(kinds, frame.Kind)
	}
	return kinds
}

// dial opens one downstream session. Returns: the client socket, nil when the session was refused
// before it began, and then the status and the body of the refusal.
func (e *liveBudgetEnv) dial() (*websocket.Conn, int, string) {
	e.t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial(e.gateway, http.Header{"Authorization": []string{"Bearer caller-fixture"}})
	if err != nil {
		require.ErrorIs(e.t, err, websocket.ErrBadHandshake)
		body, readErr := io.ReadAll(response.Body)
		require.NoError(e.t, readErr)
		require.NoError(e.t, response.Body.Close())
		return nil, response.StatusCode, string(body)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	require.NoError(e.t, conn.SetReadDeadline(time.Now().Add(time.Minute)))
	return conn, response.StatusCode, ""
}

// connect opens one downstream session and completes its setup. Parameters: setup is the first
// client frame, empty for a plain one. Returns: the client socket.
func (e *liveBudgetEnv) connect(setup string) *websocket.Conn {
	e.t.Helper()
	conn, status, body := e.dial()
	require.NotNil(e.t, conn, "status %d: %s", status, body)
	sendLive(e.t, conn, cmp.Or(setup, `{"setup":{"model":"`+cmp.Or(e.options.Alias, e.options.Model)+`"}}`))
	_, ack, err := conn.ReadMessage()
	require.NoError(e.t, err)
	require.JSONEq(e.t, `{"setupComplete":{}}`, string(ack))
	return conn
}

// sendLive writes the caller's frames.
func sendLive(t *testing.T, conn *websocket.Conn, frames ...string) {
	t.Helper()
	require.NoError(t, writeFrames(conn, frames...))
}

// awaitClose reads until the gateway closes the session or wait elapses.
// Parameters: conn is a client socket and wait bounds a quiet session. Returns:
// the gateway close reason, or "" when the client had to close the socket itself.
func awaitClose(conn *websocket.Conn, wait time.Duration) string {
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				return closeErr.Text
			}
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "client_done"), time.Now().Add(time.Second))
			return ""
		}
	}
}

// finish waits for every handler and detached settlement. Parameters: none.
// Returns: none; afterwards balances and logs are durable and stable.
func (e *liveBudgetEnv) finish() {
	e.t.Helper()
	done := make(chan struct{})
	go func() { e.handlers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(45 * time.Second):
		e.t.Fatal("Live handlers did not finish")
	}
	drainLiveSettlements(e.t)
}

// consumeLogs returns the consume rows of all sessions.
func (e *liveBudgetEnv) consumeLogs() []model.Log {
	e.t.Helper()
	var rows []model.Log
	require.NoError(e.t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&rows).Error)
	return rows
}

// settled waits for the only session of the environment and checks that it was settled once, and
// that its log, the user and a limited token state the same charge. Returns: that log.
func (e *liveBudgetEnv) settled() model.Log {
	e.t.Helper()
	e.finish()
	rows := e.consumeLogs()
	require.Len(e.t, rows, 1, "a session settles exactly once")
	user, token := liveBalances(e.t)
	require.EqualValues(e.t, rows[0].Quota, e.options.UserQuota-user, "the user pays what the log states")
	if !e.options.Unlimited {
		require.EqualValues(e.t, rows[0].Quota, e.options.TokenQuota-token, "the token pays what the log states")
	}
	require.GreaterOrEqual(e.t, user, -e.options.Debt, "a prepaid session leaves no debt")
	require.GreaterOrEqual(e.t, token, -e.options.Debt)
	return rows[0]
}

// untouched waits for the sessions of the environment and checks that they cost nothing.
func (e *liveBudgetEnv) untouched() {
	e.t.Helper()
	e.finish()
	user, token := liveBalances(e.t)
	require.Equal(e.t, []int64{e.options.UserQuota, e.options.TokenQuota}, []int64{user, token}, "refused work must cost nothing")
}

// liveTextFrame returns one valid native text input of exactly size bytes.
// Parameters: size is the encoded frame length. Returns: the JSON frame.
func liveTextFrame(size int) string {
	const prefix, suffix = `{"realtimeInput":{"text":"`, `"}}`
	return prefix + strings.Repeat("a", size-len(prefix)-len(suffix)) + suffix
}

// liveAudioOutputFrame returns one provider audio chunk of seconds of 24 kHz PCM.
// Parameters: seconds is the chunk duration. Returns: a native modelTurn frame.
func liveAudioOutputFrame(seconds int) string {
	data := base64.StdEncoding.EncodeToString(make([]byte, 48000*seconds))
	return `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"` + data + `"}}]}}}`
}

// liveReceiptFrame returns a terminal Live receipt in the real provider shape:
// thinking is reported outside totalTokenCount. Parameters: textIn, audioIn,
// remainder, textOut, audioOut and thoughts are token counts. Returns: JSON.
func liveReceiptFrame(textIn, audioIn, remainder, textOut, audioOut, thoughts int64) string {
	prompt, response := textIn+audioIn+remainder, textOut+audioOut
	return fmt.Sprintf(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":%d,"responseTokenCount":%d,"totalTokenCount":%d,"thoughtsTokenCount":%d,"promptTokensDetails":[{"modality":"TEXT","tokenCount":%d},{"modality":"AUDIO","tokenCount":%d}],"responseTokensDetails":[{"modality":"TEXT","tokenCount":%d},{"modality":"AUDIO","tokenCount":%d}]}}`,
		prompt, response, prompt+response, thoughts, textIn, audioIn, textOut, audioOut)
}

// liveReceiptQuota prices one fixture receipt with the published Live rates.
// Parameters: as liveReceiptFrame. Returns: the exact unrounded quota of that
// receipt. The unattributed prompt remainder uses the dearest (audio) rate and
// thinking is billed besides the text output.
func liveReceiptQuota(textIn, audioIn, remainder, textOut, audioOut, thoughts int64) float64 {
	return float64(textIn)*0.375 + float64(audioIn+remainder)*1.5 + float64(textOut+thoughts)*2.25 + float64(audioOut)*6
}
