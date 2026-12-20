package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestHeliumMCPMediaReplayAdmission checks the owner and token holds for a
// document replayed after a local tool call. The synthetic provider measures
// 10,000 input tokens on each round and charges two output tokens per receipt.
func TestHeliumMCPMediaReplayAdmission(t *testing.T) {
	const body = `{"model":"alias","max_tokens":128,"messages":[{"role":"user","content":[{"type":"text","text":"Check this document"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}]}],"tools":[{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"}]}`
	for _, tc := range []struct {
		name               string
		owner, token       int64
		rounds             int32
		channel, wantError int
	}{
		{"owner_short", 15_000, 40_000, 1, channeltype.Gemini, http.StatusForbidden},
		{"token_short", 40_000, 15_000, 1, channeltype.Gemini, http.StatusForbidden},
		{"funded", 40_000, 40_000, 2, channeltype.Gemini, 0},
		{"count_failure", 40_000, 40_000, 1, channeltype.Gemini, http.StatusBadGateway},
		{"vertex_short", 15_000, 40_000, 1, channeltype.VertextAI, http.StatusForbidden},
		{"vertex_funded", 40_000, 40_000, 2, channeltype.VertextAI, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, tc.owner, false)
			oldMax := config.MCPMaxToolRounds
			config.MCPMaxToolRounds = 2
			t.Cleanup(func() { config.MCPMaxToolRounds = oldMax })
			alias, toolCalls := heliumMCPRegisterProbe(t)
			var generation, counts atomic.Int32
			var heldOwner, heldToken atomic.Int64
			provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var wire json.RawMessage
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&wire); err != nil || !strings.Contains(string(wire), "JVBERg==") {
					http.Error(w, "missing native document", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, ":countTokens") {
					if counts.Add(1) == 2 {
						if !strings.Contains(string(wire), "local result") {
							t.Error("the next count must include the latest tool result")
						}
						if tc.wantError == http.StatusBadGateway {
							http.Error(w, "count unavailable", http.StatusServiceUnavailable)
							return
						}
					}
					if _, err := fmt.Fprint(w, `{"totalTokens":10000,"promptTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"DOCUMENT","tokenCount":9900}]}`); err != nil {
						t.Errorf("write token count: %v", err)
					}
					return
				}
				if !strings.HasSuffix(r.URL.Path, ":generateContent") {
					http.Error(w, "unexpected provider route", http.StatusBadRequest)
					return
				}
				round := generation.Add(1)
				var owner model.User
				var token model.Token
				if err := model.DB.First(&owner, fallbackUserID).Error; err != nil {
					t.Errorf("read owner: %v", err)
				}
				if err := model.DB.First(&token, fallbackTokenID).Error; err != nil {
					t.Errorf("read token: %v", err)
				}
				heldOwner.Store(tc.owner - owner.Quota)
				heldToken.Store(tc.token - token.RemainQuota)
				parts := `[{"text":"done"}]`
				if round == 1 {
					parts = `[{"functionCall":{"name":"probe","args":{}}}]`
				}
				if _, err := fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":%s},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10000,"candidatesTokenCount":2,"totalTokenCount":10002}}`, parts); err != nil {
					t.Errorf("write receipt: %v", err)
				}
			}))
			t.Cleanup(provider.Close)
			prior := client.HTTPClient
			client.HTTPClient = provider.Client()
			t.Cleanup(func() { client.HTTPClient = prior })
			c, w, id := protocolContext(t, tc.channel, "gemini-helium", "/v1/messages", body, provider.URL, tc.owner, 1, false, &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1})
			if tc.channel == channeltype.VertextAI {
				c.Set(ctxkey.Config, model.ChannelConfig{VertexAIProjectID: providerMatrixVertexProject})
				key := fmt.Sprintf("vertexai-token-%d", fallbackChannelID)
				vertexai.Cache.Set(key, providerMatrixVertexToken, time.Minute)
				t.Cleanup(func() { vertexai.Cache.Delete(key) })
			}
			channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
			require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{alias: {}}}))
			responseNamespaceCleanLedger(t, id)
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", fallbackTokenID).Update("remain_quota", tc.token).Error)
			c.Set(ctxkey.TokenQuota, tc.token)
			apiErr := RelayClaudeMessagesHelper(c)
			drainCriticalTasks(t)
			t.Logf("counts=%d generations=%d held_owner=%d held_token=%d", counts.Load(), generation.Load(), heldOwner.Load(), heldToken.Load())
			require.EqualValues(t, 2, counts.Load(), "count each distinct media prompt once")
			require.EqualValues(t, 1, toolCalls.Load())
			require.Equal(t, tc.rounds, generation.Load(), "each dispatch must fund the replayed document")
			if tc.wantError != 0 {
				require.NotNil(t, apiErr)
				require.Equal(t, tc.wantError, apiErr.StatusCode)
			} else {
				require.Nil(t, apiErr)
				require.Equal(t, http.StatusOK, w.Code)
				require.Contains(t, w.Body.String(), "done")
			}
			charge := int64(tc.rounds) * 10_002
			// Allow settlement of an earlier round if its unused cap is released.
			require.GreaterOrEqual(t, heldOwner.Load(), charge+126)
			require.Equal(t, heldOwner.Load(), heldToken.Load())
			require.EqualValues(t, charge, requestCostQuota(t, id))
			require.EqualValues(t, tc.owner-charge, reloadUserQuota(t))
			var token model.Token
			require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
			require.EqualValues(t, tc.token-charge, token.RemainQuota)
			require.EqualValues(t, charge, token.UsedQuota)
		})
	}
}

// TestMCPNativeGoogleAudioReceipts verifies that every round contributes its measured
// audio and that a missing cache breakdown stays uncertain through aggregation.
func TestMCPNativeGoogleAudioReceipts(t *testing.T) {
	first := &relaymodel.Usage{
		PromptTokens:        100,
		PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{AudioTokens: 60, CachedTokens: 20},
		NativeGoogleAudio:   &relaymodel.NativeGoogleAudioUsage{Tokens: 60, CachedTokens: 15, CachedKnown: true},
	}
	second := &relaymodel.Usage{
		PromptTokens:        200,
		PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{AudioTokens: 120, CachedTokens: 30},
		NativeGoogleAudio:   &relaymodel.NativeGoogleAudioUsage{Tokens: 120, CachedTokens: 10, CachedKnown: true},
	}
	merged, err := mergeUsage(nil, first)
	require.NoError(t, err)
	merged, err = mergeUsage(merged, second)
	require.NoError(t, err)
	require.Equal(t, 300, merged.PromptTokens)
	require.Equal(t, 180, merged.PromptTokensDetails.AudioTokens)
	require.Equal(t, 50, merged.PromptTokensDetails.CachedTokens)
	require.Equal(t, &relaymodel.NativeGoogleAudioUsage{Tokens: 180, CachedTokens: 25, CachedKnown: true}, merged.NativeGoogleAudio)
	require.Equal(t, 60, first.NativeGoogleAudio.Tokens)
	require.Equal(t, 120, second.NativeGoogleAudio.Tokens)
	second.NativeGoogleAudio.CachedKnown = false
	merged, err = mergeUsage(merged, second)
	require.NoError(t, err)
	require.False(t, merged.NativeGoogleAudio.CachedKnown)
}
