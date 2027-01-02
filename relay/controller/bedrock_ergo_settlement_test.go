package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// TestBedrockErgoRelaySettlement reaches RelayTextHelper and the real AWS SDK
// with a loopback provider. It observes both durable holds at the paid boundary,
// exact receipt settlement, and the reservation floor on incomplete receipts.
func TestBedrockErgoRelaySettlement(t *testing.T) {
	for _, profile := range []struct {
		id, region                 string
		input, read, write, output float64
	}{
		{utils.ErgoGlobal, "ca-central-1", 1, .03, 1.25, 3},
		{utils.ErgoUS, "us-west-2", 1.1, .033, 1.375, 3.3},
	} {
		for _, stream := range []bool{false, true} {
			for _, partial := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%v/partial=%v", profile.id, stream, partial), func(t *testing.T) {
					const balance int64 = 1_000_000
					const outputLimit = 1000
					xaiVideoSetup(t, balance, false)
					oldPre := config.PreConsumedQuota
					config.PreConsumedQuota = 20
					t.Cleanup(func() { config.PreConsumedQuota = oldPre })
					type dispatch struct {
						path                string
						userHold, tokenHold int64
						payload             string
					}
					atDispatch := make(chan dispatch, 1)
					var calls atomic.Int32
					receipt := map[string]any{
						"inputTokens": 100, "cacheReadInputTokens": 2000,
						"cacheWriteInputTokens": 400, "outputTokens": 100, "totalTokens": 2600,
					}
					if partial {
						receipt["totalTokens"] = 1
					}
					frames := append([]byte{}, awsSecurityFrame(t, "messageStart", map[string]any{"role": "assistant"})...)
					frames = append(frames, awsSecurityFrame(t, "contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": "done"}})...)
					frames = append(frames, awsSecurityFrame(t, "messageStop", map[string]any{"stopReason": "end_turn"})...)
					if !partial {
						frames = append(frames, awsSecurityFrame(t, "metadata", map[string]any{"usage": receipt})...)
					}
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						var user model.User
						var token model.Token
						if model.DB.First(&user, fallbackUserID).Error != nil || model.DB.First(&token, fallbackTokenID).Error != nil {
							http.Error(w, "fixture read failed", 500)
							return
						}
						raw, _ := io.ReadAll(r.Body)
						atDispatch <- dispatch{r.URL.Path, balance - user.Quota, balance - token.RemainQuota, string(raw)}
						if stream {
							w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
							w.Header().Set("X-Amzn-Bedrock-Content-Type", "application/json")
							_, _ = w.Write(frames)
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{"output": map[string]any{"message": map[string]any{"role": "assistant", "content": []map[string]any{{"text": "done"}}}}, "stopReason": "end_turn", "usage": receipt})
					}))
					t.Cleanup(upstream.Close)
					t.Setenv("AWS_ENDPOINT_URL", upstream.URL)
					t.Setenv("AWS_MAX_ATTEMPTS", "1")
					prompt := strings.Repeat("input ", 3000)
					body := fmt.Sprintf(`{"model":"alias","messages":[{"role":"user","content":%q}],"max_tokens":%d,"stream":%v}`, prompt, outputLimit, stream)
					c, w, id := protocolContext(t, channeltype.AwsClaude, profile.id, "/v1/chat/completions", body, upstream.URL, balance, 1, false, nil)
					c.Set(ctxkey.Config, model.ChannelConfig{Region: profile.region, AK: "synthetic-access", SK: "synthetic-secret"})
					if stream {
						c.Writer = &awsSecurityWriter{ResponseWriter: c.Writer, notify: make(chan bool)}
					}
					apiErr := RelayTextHelper(c)
					drainCriticalTasks(t)
					require.EqualValues(t, 1, calls.Load(), fmt.Sprint(apiErr))
					var dispatched dispatch
					select {
					case dispatched = <-atDispatch:
					default:
						t.Fatal("SDK invocation did not observe durable hold")
					}
					wantSuffix := "/converse"
					if stream {
						wantSuffix = "/converse-stream"
					}
					require.Equal(t, "/model/"+profile.id+wantSuffix, dispatched.path)
					require.Contains(t, dispatched.payload, `"maxTokens":1000`)
					meta := metalib.GetByContext(c)
					require.NotNil(t, meta)
					require.Equal(t, profile.id, meta.ActualModelName)
					hold := int64(math.Ceil((float64(meta.PromptTokens)*profile.write + float64(config.PreConsumedQuota)*profile.input + outputLimit*profile.output) * ratio.MilliTokensUsd))
					require.Equal(t, hold, dispatched.userHold, "whole prompt must be funded at the write tariff before dispatch")
					require.Equal(t, hold, dispatched.tokenHold)
					charge := requestCostQuota(t, id)
					if partial {
						require.GreaterOrEqual(t, charge, hold)
						if stream {
							require.NotNil(t, apiErr)
							require.NotContains(t, w.Body.String(), "[DONE]")
						}
					} else {
						require.Nil(t, apiErr)
						want := int64(math.Ceil((100*profile.input + 2000*profile.read + 400*profile.write + 100*profile.output) * ratio.MilliTokensUsd))
						require.Equal(t, want, charge, "disjoint provider buckets are charged exactly once")
						require.Less(t, charge, hold)
						if stream {
							require.Contains(t, w.Body.String(), "[DONE]")
						}
					}
					require.Equal(t, balance-charge, reloadUserQuota(t))
					var token model.Token
					require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
					require.Equal(t, balance-charge, token.RemainQuota)
					var logs []model.Log
					require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Find(&logs).Error)
					require.Len(t, logs, 1)
					require.EqualValues(t, charge, logs[0].Quota)
					if partial {
						require.Equal(t, true, logs[0].Metadata["billing_estimated"])
					}
					require.True(t, c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded))
					require.False(t, BillingAllowsRetry(c))
				})
			}
		}
	}
}
