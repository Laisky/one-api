package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestHeliumMCPMediaReplayAdmission checks the owner and token holds for a
// document replayed after a local tool call. The synthetic provider measures
// 10,000 input tokens on each round and charges two output tokens per receipt.
func TestHeliumMCPMediaReplayAdmission(t *testing.T) {
	const body = `{"model":"alias","max_tokens":128,"messages":[{"role":"user","content":[{"type":"text","text":"Check this document"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}]}],"tools":[{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"}]}`
	for _, tc := range []struct {
		name         string
		owner, token int64
		rounds       int32
	}{
		{"owner_short", 15_000, 40_000, 1},
		{"token_short", 40_000, 15_000, 1},
		{"funded", 40_000, 40_000, 2},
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
					counts.Add(1)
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
			c, w, id := protocolContext(t, channeltype.Gemini, "gemini-helium", "/v1/messages", body, provider.URL, tc.owner, 1, false, &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1})
			channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
			require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{alias: {}}}))
			responseNamespaceCleanLedger(t, id)
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", fallbackTokenID).Update("remain_quota", tc.token).Error)
			c.Set(ctxkey.TokenQuota, tc.token)
			apiErr := RelayClaudeMessagesHelper(c)
			drainCriticalTasks(t)
			t.Logf("counts=%d generations=%d held_owner=%d held_token=%d", counts.Load(), generation.Load(), heldOwner.Load(), heldToken.Load())
			require.Positive(t, counts.Load())
			require.EqualValues(t, 1, toolCalls.Load())
			require.Equal(t, tc.rounds, generation.Load(), "each dispatch must fund the replayed document")
			if tc.rounds == 1 {
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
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
