package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// vertexAvatarPrices is the operator's entry for the Vertex AI pricing row "Gemini 3.8 Live API",
// Non-global (https://cloud.google.com/vertex-ai/generative-ai/pricing, fetched 2026-11-18): text
// $0.75 in / $4.50 out, audio $3.00 in / $12.00 out, video/image $1.00 in and, unless video leaves
// it out, "Output: video (avatar)" $1.00 per 1M tokens.
func vertexAvatarPrices(t *testing.T, video string) *model.ModelConfigLocal {
	t.Helper()
	entry := &model.ModelConfigLocal{}
	require.NoError(t, json.Unmarshal([]byte(`{"ratio": 0.375, "completion_ratio": 6,
		"audio": {"prompt_ratio": 4, "completion_ratio": 4}, "image": {"prompt_ratio": 1.3333333333333333}`+video+`}`), entry))
	return entry
}

// TestGeminiLiveDurableAccounting settles sessions of the Developer API and of Vertex AI against
// a SQLite ledger with the production reservation, prices, collector and detached settlement.
// Measured sessions get the rest of their reservation back, and missing receipts keep it as an
// estimate that is marked as one.
func TestGeminiLiveDurableAccounting(t *testing.T) {
	const live, unlisted, google, vertex = "gemini-3.8-live", "operator-configured-live-id", channeltype.Gemini, channeltype.VertextAI
	type receipt struct {
		frame         string
		input, output int
	}
	voice := receipt{`{"serverContent":{"modelTurn":{},"turnComplete":true},"usageMetadata":{"promptTokenCount":100,"responseTokenCount":200,"totalTokenCount":300,` +
		`"promptTokensDetails":[{"modality":"AUDIO","tokenCount":100}],` +
		`"responseTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":100}]}}`, 100, 200}
	media := receipt{`{"serverContent":{"modelTurn":{},"turnComplete":true},"usageMetadata":{"promptTokenCount":400,"responseTokenCount":200,"totalTokenCount":600,` +
		`"promptTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":100},{"modality":"IMAGE","tokenCount":100},{"modality":"VIDEO","tokenCount":100}],` +
		`"responseTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":100}]}}`, 400, 200}
	avatar := receipt{`{"serverContent":{"modelTurn":{},"turnComplete":true},"usageMetadata":{"promptTokenCount":100,"responseTokenCount":1400,"totalTokenCount":1500,` +
		`"promptTokensDetails":[{"modality":"TEXT","tokenCount":100}],` +
		`"responseTokensDetails":[{"modality":"TEXT","tokenCount":400},{"modality":"VIDEO","tokenCount":1000}]}}`, 100, 1400}
	operator := vertexLivePrices()
	for name, tc := range map[string]struct {
		channel            int
		model              string
		prices             *model.ModelConfigLocal
		receipt            receipt
		pending, unlimited bool
		group              float64
		want               int64
		// unpriced means that the receipt has tokens without a price of their own.
		unpriced bool
	}{
		"measured":          {channel: google, model: live, receipt: voice, group: 1, want: 975},
		"idle":              {channel: google, model: live, group: 1},
		"missing receipt":   {channel: google, model: live, pending: true, group: 1, want: 22_500},
		"partial":           {channel: google, model: live, receipt: voice, pending: true, group: 1, want: 22_500},
		"group":             {channel: google, model: live, receipt: voice, group: 2, want: 1_950},
		"free group":        {channel: google, model: live, receipt: voice},
		"free unfinished":   {channel: google, model: live, receipt: voice, pending: true},
		"unlimited token":   {channel: google, model: live, receipt: voice, unlimited: true, group: 1, want: 975},
		"vertex":            {channel: vertex, model: live, prices: &operator, receipt: media, group: 1, want: 100 * (1 + 4 + 6 + 6 + 3 + 20)},
		"vertex unlisted":   {channel: vertex, model: unlisted, prices: &operator, receipt: media, group: 1, want: 4_000},
		"vertex idle":       {channel: vertex, model: live, prices: &operator, group: 1},
		"vertex missing":    {channel: vertex, model: live, prices: &operator, pending: true, group: 1, want: 3_000 * (4 + 20)},
		"vertex partial":    {channel: vertex, model: live, prices: &operator, receipt: media, pending: true, group: 1, want: 72_000},
		"vertex group":      {channel: vertex, model: live, prices: &operator, receipt: media, group: 2, want: 8_000},
		"vertex free group": {channel: vertex, model: live, prices: &operator, receipt: media},
		// 100 x $0.75 + 400 x $4.50 + 1000 x $1.00 = $0.002875 = 1437.5 quota.
		"avatar": {channel: vertex, model: live, prices: vertexAvatarPrices(t, `, "video": {"output_token_ratio": 1.3333333333333333}`),
			receipt: avatar, group: 1, want: 1_438},
		// The entry leaves the price out, so that Vertex's own applies.
		"avatar inherited": {channel: vertex, model: live, prices: vertexAvatarPrices(t, ""), receipt: avatar, group: 1, want: 1_438},
		// Without any price the 1000 avatar tokens cost the $12.00 of audio output: 6937.5.
		"avatar unpriced": {channel: vertex, model: unlisted, prices: vertexAvatarPrices(t, ""), receipt: avatar, group: 1, want: 6_938, unpriced: true},
	} {
		t.Run(name, func(t *testing.T) {
			const balance int64 = 1_000_000
			useLiveLedger(t, ":memory:", func() {})
			seedLiveWallet(t, balance, balance, tc.unlimited)
			channel := &model.Channel{Id: liveTestChannelID, UUID: liveTestChannelUUID, Type: tc.channel, Name: "live-channel",
				Status: model.ChannelStatusEnabled, Group: "default", Models: tc.model}
			if tc.prices != nil {
				require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{tc.model: *tc.prices}))
			}
			require.NoError(t, model.DB.Create(channel).Error)
			require.NoError(t, model.DB.First(channel, channel.Id).Error)
			m := vertexLiveFixtureMeta(tc.model)
			if tc.channel == google {
				m = &meta.Meta{ChannelType: google, APIType: apitype.Gemini, Mode: relaymode.Realtime, ActualModelName: tc.model}
			}
			m.UserId, m.UserUUID, m.TokenId, m.TokenUUID, m.TokenName = liveTestUserID, liveTestUserUUID, liveTestTokenID, liveTestTokenUUID, "live-token"
			m.ChannelId, m.ChannelUUID, m.StartTime = channel.Id, channel.UUID, time.Now()
			prices := liveSessionPricing(t.Context(), m, channel, tc.group)
			reserved, err := estimateRealtimeSessionReservation(m, prices)
			require.NoError(t, err)
			require.GreaterOrEqual(t, reserved, tc.want, "the reservation covers the receipt")
			if reserved > 0 {
				require.NoError(t, model.PreConsumeTokenQuota(t.Context(), m.TokenId, reserved))
			}
			user, _ := liveBalances(t)
			require.Equal(t, balance-reserved, user, "the reservation reaches the balance")

			collector := realtime.NewGeminiLedger()
			if tc.receipt.frame != "" {
				require.NoError(t, collector.Observe([]byte(tc.receipt.frame)))
			}
			ledger := collector.Finish(tc.pending)
			usage := &relaymodel.Usage{Realtime: ledger, PromptTokens: int(ledger.InputTokens), CompletionTokens: int(ledger.OutputTokens)}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			// The client has already left when the settlement starts.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/realtime?model="+tc.model, nil)
			c.Set(ctxkey.RequestId, "gemini-accounting")
			gmw.SetLogger(c, logger.Logger)
			require.Equal(t, float64(tc.want), settleRealtimeQuota(c, m, usage, realtimeReservation{Reserved: reserved, EstimateFloor: reserved}, prices, 0))
			drainLiveSettlements(t)

			var account model.User
			var token model.Token
			require.NoError(t, model.DB.First(&account, m.UserId).Error)
			require.NoError(t, model.DB.First(&token, m.TokenId).Error)
			require.NoError(t, model.DB.First(channel, channel.Id).Error)
			charged := tc.want
			if tc.unlimited {
				charged = 0
			}
			require.Equal(t, []int64{balance - tc.want, tc.want, tc.want, balance - charged, charged},
				[]int64{account.Quota, account.UsedQuota, channel.UsedQuota, token.RemainQuota, token.UsedQuota})
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", "gemini-accounting", model.LogTypeConsume).Find(&logs).Error)
			require.Len(t, logs, 1, "a settlement writes one consume log")
			row := logs[0]
			require.EqualValues(t, tc.want, row.Quota)
			require.Equal(t, []int{tc.receipt.input, tc.receipt.output}, []int{row.PromptTokens, row.CompletionTokens})
			require.Equal(t, !tc.pending && !tc.unpriced, row.Metadata["realtime_billing_complete"])
			require.Equal(t, tc.pending && tc.want > 0, row.Metadata[model.LogMetadataKeyEstimatedCharge] == true, "a free session needs no estimate")
			encoded, err := json.Marshal(row.Metadata)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), liveTestTokenKey)
			issues, err := json.Marshal(row.Metadata["realtime_billing_issues"])
			require.NoError(t, err)
			require.Equal(t, tc.unpriced, strings.Contains(string(issues), "video output"), "billing issues: %s", issues)
		})
	}
}
