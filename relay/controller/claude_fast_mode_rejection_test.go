package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestClaudeFastModeRejectedBeforeDispatch drives native Claude Messages
// admission with speed controls. A fast request for a model that the channel's
// platform does not serve at fast speed must be refused before the upstream call
// and every hold refunded; a served fast request and standard speed must reach
// the provider.
func TestClaudeFastModeRejectedBeforeDispatch(t *testing.T) {
	ensureResponseFallbackFixtures(t)
	oldRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(oldRedis) })
	oldLogging := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(true)
	t.Cleanup(func() { config.SetLogConsumeEnabled(oldLogging) })

	for _, tc := range []struct {
		name     string
		channel  int
		model    string
		speed    string
		rejected bool
	}{
		// Opus 5.5 sells fast mode at 2x on the first-party API and not on the clouds.
		{"native_opus55_fast", channeltype.Anthropic, "claude-opus-5-5", `"fast"`, false},
		{"vertex_opus55_fast", channeltype.VertextAI, "claude-opus-5-5", `"fast"`, true},
		{"bedrock_opus55_fast", channeltype.AwsClaude, "claude-opus-5-5", `"fast"`, true},
		{"foundry_opus55_fast", channeltype.Azure, "claude-opus-5-5", `"fast"`, true},
		// Opus 5.6 sells fast mode at 2x on Vertex AI only.
		{"native_opus56_fast", channeltype.Anthropic, "claude-opus-5-6", `"fast"`, true},
		{"native_sonnet56_fast", channeltype.Anthropic, "claude-sonnet-5-6", `"fast"`, true},
		{"native_opus5_fast_uppercase", channeltype.Anthropic, "claude-opus-5", `"FAST"`, true},
		{"native_opus56_standard", channeltype.Anthropic, "claude-opus-5-6", `"standard"`, false},
		{"native_opus55_null", channeltype.Anthropic, "claude-opus-5-5", `null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := seedRetryDoubleChargeUser(t)
			var before model.Token
			require.NoError(t, model.DB.First(&before, fallbackTokenID).Error)
			var hits atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer upstream.Close()
			oldClient := client.HTTPClient
			client.HTTPClient = upstream.Client()
			defer func() { client.HTTPClient = oldClient }()

			c := setupClaudeRetryContext(t, httptest.NewRecorder(), upstream.URL)
			c.Set(ctxkey.Channel, tc.channel)
			c.Set(ctxkey.ChannelModel, &model.Channel{Id: fallbackAnthropicChannelID, Type: tc.channel})
			c.Set(ctxkey.RequestModel, tc.model)
			requestID := "claude-fast-mode-" + tc.name
			c.Set(ctxkey.RequestId, requestID)
			require.NoError(t, model.UpdateUserRequestCostQuotaByRequestID(fallbackUserID, requestID, 0))
			payload := fmt.Sprintf(`{"model":%q,"max_tokens":64,"speed":%s,"messages":[{"role":"user","content":"hello"}]}`, tc.model, tc.speed)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(payload))
			c.Request.Header.Set("Content-Type", "application/json")
			gmw.SetLogger(c, logger.Logger)

			failure := RelayClaudeMessagesHelper(c)
			if !tc.rejected {
				require.Positive(t, hits.Load(), "a served speed must reach the provider")
				if failure != nil {
					require.NotContains(t, failure.RawError.Error(), "fast mode")
				}
				drainCriticalTasks(t)
				return
			}
			require.NotNil(t, failure)
			require.ErrorContains(t, failure.RawError, "fast mode")
			require.Equal(t, http.StatusBadRequest, failure.StatusCode, "a refused client control is a 400, not a provider failure")
			require.Zero(t, hits.Load(), "fast mode must be refused before dispatch")
			require.False(t, c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded))
			drainCriticalTasks(t)
			require.Equal(t, start, reloadUserQuota(t))
			var after model.Token
			require.NoError(t, model.DB.First(&after, fallbackTokenID).Error)
			require.Equal(t, before.RemainQuota, after.RemainQuota)
			require.Equal(t, before.UsedQuota, after.UsedQuota)
			require.Zero(t, requestCostQuota(t, requestID))
		})
	}
}
