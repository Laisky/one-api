package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestAstra63NativeTariffIsolationHTTP uses real channel selection, mocked HTTP
// and the quota ledger to observe dispatch and settlement rather than just catalog
// presence. GPT-6.2 Cyber follows the same launch policy, which also covers the
// legacy reseller channel types sharing the compatible catalog; the older GPT-6
// Cyber keeps its historical compatible-channel fallback.
func TestAstra63NativeTariffIsolationHTTP(t *testing.T) {
	const (
		astra       = "gpt-6.3-astra"
		cyber       = "gpt-6.2-cyber"
		legacyCyber = "gpt-6-cyber"
	)
	const balance = int64(100_000)
	operator := model.ModelConfigLocal{Ratio: 2 * billingratio.MilliTokensUsd, CompletionRatio: 4}
	for _, tc := range []struct {
		name, protocol, actual, requested, overrideModel string
		channel                                          int
		charge                                           int64
	}{
		{"compatible direct default", "chat", astra, astra, "", channeltype.OpenAICompatible, 0},
		{"compatible mapped default", "chat", astra, "alias", "", channeltype.OpenAICompatible, 0},
		{"compatible responses default", "responses", astra, "alias", "", channeltype.OpenAICompatible, 0},
		{"compatible alias override is not mapped tariff", "chat", astra, "alias", "alias", channeltype.OpenAICompatible, 0},
		{"compatible mapped override", "chat", astra, "alias", astra, channeltype.OpenAICompatible, 28},
		{"custom mapped default", "chat", astra, "alias", "", channeltype.Custom, 0},
		{"azure mapped default", "chat", astra, "alias", "", channeltype.Azure, 0},
		{"azure mapped override", "chat", astra, "alias", astra, channeltype.Azure, 28},
		{"native mapped default", "chat", astra, "alias", "", channeltype.OpenAI, 120},
		{"legacy compatible default", "chat", "gpt-6.2-astra", "alias", "", channeltype.OpenAICompatible, 120},
		{"cyber compatible direct default", "chat", cyber, cyber, "", channeltype.OpenAICompatible, 0},
		{"cyber compatible responses default", "responses", cyber, "alias", "", channeltype.OpenAICompatible, 0},
		{"cyber custom mapped default", "chat", cyber, "alias", "", channeltype.Custom, 0},
		{"cyber compatible mapped override", "chat", cyber, "alias", cyber, channeltype.OpenAICompatible, 28},
		{"cyber native mapped default", "chat", cyber, "alias", "", channeltype.OpenAI, 600},
		{"cyber legacy reseller default", "chat", cyber, "alias", "", channeltype.API2D, 0},
		{"cyber legacy reseller override", "chat", cyber, "alias", cyber, channeltype.API2D, 28},
		{"astra legacy reseller default", "chat", astra, "alias", "", channeltype.CloseAI, 0},
		{"legacy cyber compatible default", "chat", legacyCyber, "alias", "", channeltype.OpenAICompatible, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			var calls atomic.Int32
			seen := make(chan string, 1)
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var payload struct{ Model string }
				_ = json.NewDecoder(r.Body).Decode(&payload)
				seen <- payload.Model
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/responses") {
					_, _ = io.WriteString(w, `{"id":"resp-astra","object":"response","status":"completed","model":"`+tc.actual+`","service_tier":"default","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ack"}]}],"usage":{"input_tokens":20,"output_tokens":2,"total_tokens":22}}`)
					return
				}
				_, _ = io.WriteString(w, `{"id":"chatcmpl-astra","object":"chat.completion","model":"`+tc.actual+`","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ack"}}],"usage":{"prompt_tokens":20,"completion_tokens":2,"total_tokens":22}}`)
			}))
			t.Cleanup(upstream.Close)
			previous := client.HTTPClient
			client.HTTPClient = upstream.Client()
			t.Cleanup(func() { client.HTTPClient = previous })
			path, body := lyriaProtocolRequest(tc.protocol, false)
			body = strings.Replace(body, `"alias"`, `"`+tc.requested+`"`, 1)
			c, writer, requestID := protocolContext(t, tc.channel, tc.actual, path, body, upstream.URL, balance, 1, false, nil)
			if tc.channel == channeltype.Azure {
				c.Set(ctxkey.Config, model.ChannelConfig{APIVersion: "2025-04-01-preview"})
			}
			if tc.overrideModel != "" {
				channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
				require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{tc.overrideModel: operator}))
			}
			clearNativeSettledLedger(t, requestID)
			apiErr := relayLyriaProtocol(c, tc.protocol)
			drainCriticalTasks(t)
			if tc.charge == 0 {
				require.Zero(t, calls.Load(), "missing/alias-only channel tariff must not dispatch")
				require.NotNil(t, apiErr)
				require.Contains(t, apiErr.Error.Message, "explicit positive input and output pricing")
				require.Equal(t, balance, reloadUserQuota(t))
				require.Zero(t, consumeLogQuota(t, requestID))
				return
			}
			require.Nil(t, apiErr)
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, tc.actual, <-seen)
			require.Contains(t, writer.Body.String(), "ack")
			require.Equal(t, balance-tc.charge, reloadUserQuota(t))
			require.Equal(t, tc.charge, consumeLogQuota(t, requestID))
		})
	}
}
