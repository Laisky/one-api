package zhipu_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/controller"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/zhipu"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	glmCreate    = `{"type":"response.create"}`
	glmSpeech    = `{"type":"input_audio_buffer.append","audio":"AAAA"}`
	glmCommitted = `{"type":"input_audio_buffer.committed","item_id":"turn"}`
	glmHeartbeat = `{"type":"heartbeat"}`
)

// glmSession is one GLM-Realtime session through the production controller with a
// loopback provider and an isolated wallet.
type glmSession struct {
	client  *websocket.Conn
	quota   int64
	settled chan struct{}
}

// openGLMRealtime starts a glm-realtime-flash session. Parameters: t owns cleanup, quota
// seeds the user and the finite token, script plays the provider, whose session ends when
// it returns, and change adjusts the channel. Returns: the session.
func openGLMRealtime(t *testing.T, quota int64, script func(conn *websocket.Conn), change ...func(*model.Channel)) *glmSession {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Log{}))
	previousDB, previousLog, previousBatch := model.DB, model.LOG_DB, config.BatchUpdateEnabled
	previousSQLite, previousRedis, previousLogging := common.UsingSQLite.Load(), common.IsRedisEnabled(), config.IsLogConsumeEnabled()
	model.DB, model.LOG_DB, config.BatchUpdateEnabled = db, db, false
	common.UsingSQLite.Store(true)
	common.SetRedisEnabled(false)
	config.SetLogConsumeEnabled(true)

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		script(conn)
	}))
	t.Cleanup(provider.Close)
	zhipu.UseRealtimeEndpoint(t, "ws"+strings.TrimPrefix(provider.URL, "http"))

	userUUID := "018f0000-0000-7000-8000-000000009801"
	require.NoError(t, db.Create(&model.User{Id: 9801, UUID: userUUID, Username: "glm-user", Password: "hash",
		Status: model.UserStatusEnabled, Group: "default", Quota: quota}).Error)
	require.NoError(t, db.Create(&model.Token{Id: 9802, UUID: "018f0000-0000-7000-8000-000000009802", UserId: 9801, UserUUID: &userUUID,
		Key: "glm-token-key", Name: "glm-token", Status: model.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: quota}).Error)
	channel := &model.Channel{Id: 9803, UUID: "018f0000-0000-7000-8000-000000009803", Type: channeltype.Zhipu, Name: "glm-channel",
		Status: model.ChannelStatusEnabled, Group: "default", Key: "glm-id.glm-secret", Models: "glm-realtime-flash"}
	for _, apply := range change {
		apply(channel)
	}
	require.NoError(t, db.Create(channel).Error)

	lg, err := glog.New(glog.WithName("glm-e2e"))
	require.NoError(t, err)
	session := &glmSession{quota: quota, settled: make(chan struct{})}
	engine := gin.New()
	engine.GET("/v1/realtime", func(c *gin.Context) {
		defer close(session.settled)
		gmw.SetLogger(c, lg)
		for key, value := range map[string]any{ctxkey.RequestId: fmt.Sprintf("glm-%d", time.Now().UnixNano()), ctxkey.Id: 9801,
			ctxkey.UserUUID: userUUID, ctxkey.TokenId: 9802, ctxkey.TokenName: "glm-token", ctxkey.TokenQuota: quota,
			ctxkey.Group: "default", ctxkey.Channel: channeltype.Zhipu, ctxkey.Config: model.ChannelConfig{},
			ctxkey.ChannelId: channel.Id, ctxkey.ChannelName: channel.Name, ctxkey.ChannelModel: channel,
			ctxkey.ChannelRatio: 1.0, ctxkey.RequestModel: "glm-realtime-flash"} {
			c.Set(key, value)
		}
		c.Request.Header.Set("Authorization", "Bearer "+channel.Key)
		controller.RelayRealtime(c)
	})
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	t.Cleanup(func() {
		<-session.settled
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, graceful.Drain(ctx))
		model.DB, model.LOG_DB, config.BatchUpdateEnabled = previousDB, previousLog, previousBatch
		common.UsingSQLite.Store(previousSQLite)
		common.SetRedisEnabled(previousRedis)
		config.SetLogConsumeEnabled(previousLogging)
		require.NoError(t, sqlDB.Close())
	})
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/realtime?model=glm-realtime-flash", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.SetReadDeadline(time.Now().Add(20*time.Second)))
	session.client = client
	return session
}

// charged waits for the settlement. Parameters: t owns assertions. Returns: the quota
// that the user and the token paid, and the consume log.
func (s *glmSession) charged(t *testing.T) (int64, model.Log) {
	t.Helper()
	<-s.settled
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, graceful.Drain(ctx))
	var user model.User
	var token model.Token
	var rows []model.Log
	require.NoError(t, model.DB.First(&user, 9801).Error)
	require.NoError(t, model.DB.First(&token, 9802).Error)
	require.NoError(t, model.LOG_DB.Find(&rows).Error)
	require.Equal(t, user.Quota, token.RemainQuota)
	require.Len(t, rows, 1)
	require.Equal(t, model.LogTypeConsume, rows[0].Type, "the session is settled, not left provisional")
	require.EqualValues(t, s.quota-user.Quota, rows[0].Quota)
	return s.quota - user.Quota, rows[0]
}

// glmAwait reads caller events until each kind arrived in order. Parameters: t reports a
// lost session, conn is the provider side and kinds are the event types. Returns: none.
func glmAwait(t *testing.T, conn *websocket.Conn, kinds ...string) {
	for _, kind := range kinds {
		for {
			var event struct {
				Type string `json:"type"`
			}
			_, message, err := conn.ReadMessage()
			if err != nil {
				t.Errorf("provider waited for %s: %v", kind, err)
				return
			}
			if json.Unmarshal(message, &event) == nil && event.Type == kind {
				break
			}
		}
	}
}

// glmSay writes provider events. Parameters: conn is the provider side and events are
// JSON texts. Returns: none.
func glmSay(conn *websocket.Conn, events ...string) {
	for _, event := range events {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(event))
	}
}

// glmQuiet answers pings until the gateway leaves. Parameters: conn is the provider side.
func glmQuiet(conn *websocket.Conn) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

// TestGLMRealtimeUnfinishedResponsesAreBilled checks what a GLM-Realtime session costs
// when its provider breaks off, refuses or leaves: receipts are charged as before, and
// every response without one costs an estimate, whether or not the account reserves.
func TestGLMRealtimeUnfinishedResponsesAreBilled(t *testing.T) {
	// 3,600 audio tokens at CNY 0.18 per 1,800 tokens, and 100 tokens of a receipt.
	estimate := int64(math.Ceil(0.36 * ratio.QuotaPerRMB))
	receipt := int64(math.Ceil(0.18 / 1800 * 100 * ratio.QuotaPerRMB))
	const (
		created = `{"type":"response.created","response":{"id":"r1"}}`
		done    = `{"type":"response.done","response":{"id":"r1","status":"completed","usage":{"total_tokens":100,"input_tokens":80,"output_tokens":20}}}`
		unknown = `{"type":"response.done","response":{"id":"r1","status":"completed","usage":{"total_tokens":0,"input_tokens":0,"output_tokens":0}}}`
	)
	leave := func(conn *websocket.Conn) {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second))
		glmQuiet(conn)
	}
	cases := []struct {
		name   string
		events []string
		script func(t *testing.T, conn *websocket.Conn)
		want   int64
	}{
		{"requested", []string{glmCreate}, func(t *testing.T, conn *websocket.Conn) { glmAwait(t, conn, "response.create") }, estimate},
		{"turn_by_voice_detection", []string{glmSpeech}, func(t *testing.T, conn *websocket.Conn) {
			glmAwait(t, conn, "input_audio_buffer.append")
			glmSay(conn, glmHeartbeat, glmCommitted)
		}, estimate},
		{"mid_answer", []string{glmCreate}, func(t *testing.T, conn *websocket.Conn) {
			glmAwait(t, conn, "response.create")
			glmSay(conn, created)
		}, estimate},
		{"mid_second_answer", []string{glmCreate, glmCreate}, func(t *testing.T, conn *websocket.Conn) {
			glmAwait(t, conn, "response.create")
			glmSay(conn, created, done)
			glmAwait(t, conn, "response.create")
		}, receipt + estimate},
		{"answer_without_usage", []string{glmCreate}, func(t *testing.T, conn *websocket.Conn) {
			glmAwait(t, conn, "response.create")
			glmSay(conn, created, unknown)
			leave(conn)
		}, estimate},
		{"paid", []string{glmCreate}, func(t *testing.T, conn *websocket.Conn) {
			glmAwait(t, conn, "response.create")
			glmSay(conn, created, done, done)
		}, receipt},
		{"refused", []string{glmCreate}, func(t *testing.T, conn *websocket.Conn) {
			glmAwait(t, conn, "response.create")
			glmSay(conn, `{"type":"error","error":{"type":"invalid_request_error","code":"invalid_event","message":"no"}}`)
		}, 0},
		{"orderly_close", []string{glmCreate}, func(t *testing.T, conn *websocket.Conn) {
			glmAwait(t, conn, "response.create")
			leave(conn)
		}, 0},
		{"idle", nil, func(t *testing.T, conn *websocket.Conn) { glmSay(conn, glmHeartbeat) }, 0},
	}
	for account, quota := range map[string]int64{"reserving": estimate * 10, "trusted": estimate * 1000} {
		for _, tc := range cases {
			t.Run(account+"/"+tc.name, func(t *testing.T) {
				session := openGLMRealtime(t, quota, func(conn *websocket.Conn) { tc.script(t, conn) })
				for _, event := range tc.events {
					require.NoError(t, session.client.WriteMessage(websocket.TextMessage, []byte(event)))
				}
				for {
					if _, _, err := session.client.ReadMessage(); err != nil {
						break
					}
				}
				charge, row := session.charged(t)
				require.Equal(t, tc.want, charge)
				if tc.want >= estimate {
					require.Equal(t, true, row.Metadata[model.LogMetadataKeyEstimatedCharge])
					require.Equal(t, false, row.Metadata["realtime_billing_complete"])
				} else {
					require.NotContains(t, row.Metadata, model.LogMetadataKeyEstimatedCharge)
				}
			})
		}
	}
}

// TestGLMRealtimeAudioIsChargedOnce verifies the price of the audio of a session, whose
// provider sends receipts but whose gateway keeps no ledger. The operator's prices are 2
// quota per text token, 6 as output, 8 per audio token and 40 as output. Tokens that one
// receipt does not attribute may be audio, whatever the other receipts say.
func TestGLMRealtimeAudioIsChargedOnce(t *testing.T) {
	const receipt = `{"type":"response.done","response":{"id":%q,"status":"completed","usage":{"total_tokens":150,"input_tokens":100,"output_tokens":50%s}}}`
	const (
		details = `,"input_token_details":{"text_tokens":20,"audio_tokens":80},"output_token_details":{"text_tokens":10,"audio_tokens":40}`
		speech  = `,"input_token_details":{"audio_tokens":100},"output_token_details":{"audio_tokens":50}`
		words   = `,"input_token_details":{"text_tokens":100},"output_token_details":{"text_tokens":50}`
		partial = `,"input_token_details":{"audio_tokens":60},"output_token_details":{"audio_tokens":20}`
		// The breakdown states more tokens than the totals, so it says nothing.
		excess = `,"input_token_details":{"text_tokens":100,"audio_tokens":50},"output_token_details":{"text_tokens":50,"audio_tokens":30}`

		unattributed = "unattributed_tokens_at_audio_price"
	)
	priced := model.ModelConfigLocal{Ratio: 2, CompletionRatio: 3, Audio: &model.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5}}
	textOnly := priced
	textOnly.Audio = nil
	for _, tc := range []struct {
		name   string
		turns  []string
		config *model.ModelConfigLocal
		want   int64
		reason any
	}{
		{"operator_price", []string{details}, &priced, 20*2 + 80*8 + 10*6 + 40*40, nil},
		{"two_turns", []string{details, details}, &priced, 2 * (20*2 + 80*8 + 10*6 + 40*40), nil},
		{"no_breakdown", []string{""}, &priced, 100*8 + 50*40, unattributed},
		{"breakdown_then_none", []string{details, ""}, &priced, 20*2 + 80*8 + 10*6 + 40*40 + 100*8 + 50*40, unattributed},
		{"speech_then_no_breakdown", []string{speech, ""}, &priced, 2 * (100*8 + 50*40), unattributed},
		{"no_breakdown_then_text", []string{"", words}, &priced, 100*8 + 50*40 + 100*2 + 50*6, unattributed},
		{"partial_breakdown", []string{partial, words}, &priced, 100*8 + 50*40 + 100*2 + 50*6, unattributed},
		{"excess_breakdown", []string{excess, ""}, &priced, 2 * (100*8 + 50*40), unattributed},
		{"only_text", []string{words, words}, &priced, 2 * (100*2 + 50*6), nil},
		// Zhipu sells text and audio at one price, which the operator changed.
		{"operator_text_price", []string{details}, &textOnly, 100*2 + 50*6, nil},
		{"operator_text_price_without_breakdown", []string{speech, ""}, &textOnly, 2 * (100*2 + 50*6), nil},
		// CNY 0.18 per 1,800 tokens at 7 CNY per USD: 7.1428 quota per token.
		{"published_price", []string{details}, nil, 1_072, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := openGLMRealtime(t, 1_000_000, func(conn *websocket.Conn) {
				for turn, breakdown := range tc.turns {
					glmAwait(t, conn, "response.create")
					glmSay(conn, fmt.Sprintf(`{"type":"response.created","response":{"id":"r%d"}}`, turn), fmt.Sprintf(receipt, fmt.Sprintf("r%d", turn), breakdown))
				}
				_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second))
				glmQuiet(conn)
			}, func(channel *model.Channel) {
				if tc.config != nil {
					require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{"glm-realtime-flash": *tc.config}))
				}
			})
			for range tc.turns {
				require.NoError(t, session.client.WriteMessage(websocket.TextMessage, []byte(glmCreate)))
			}
			for {
				if _, _, err := session.client.ReadMessage(); err != nil {
					break
				}
			}
			charge, row := session.charged(t)
			require.Equal(t, tc.want, charge)
			require.Equal(t, 100*len(tc.turns), row.PromptTokens, "the log keeps the provider's counts")
			require.Equal(t, 50*len(tc.turns), row.CompletionTokens)
			require.Equal(t, tc.reason, row.Metadata["billing_estimate_reason"])
		})
	}
}
