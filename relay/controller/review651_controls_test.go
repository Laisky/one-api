package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/stretchr/testify/require"
)

func TestReview651ClaudeChatSpeedExtension(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		reject      bool
	}{
		{"fast", `{"speed":"fast"}`, true},
		{"case-folded", `{"Speed":"fast"}`, true},
		{"standard", `{"speed":"standard"}`, false},
		{"null", `{"speed":null}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance int64 = 100000
			xaiVideoSetup(t, balance, false)
			var hits atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"fixture refusal"}}`)
			}))
			t.Cleanup(srv.Close)
			old := client.HTTPClient
			client.HTTPClient = srv.Client()
			t.Cleanup(func() { client.HTTPClient = old })
			body := fmt.Sprintf(`{"model":"alias","messages":[{"role":"user","content":"hello"}],"max_tokens":64,"extra_body":%s}`, tc.extra)
			c, _, id := protocolContext(t, channeltype.Anthropic, "claude-opus-5-6", "/v1/chat/completions", body, srv.URL, balance, 1, false, nil)
			clearNativeSettledLedger(t, id)
			failure := relayLyriaProtocol(c, "chat")
			drainCriticalTasks(t)
			require.NotNil(t, failure)
			if tc.reject {
				require.Equal(t, http.StatusBadRequest, failure.StatusCode)
				require.Contains(t, failure.Error.Message, "fast mode")
				require.Zero(t, hits.Load())
				require.Equal(t, balance, reloadUserQuota(t))
				require.Zero(t, consumeLogQuota(t, id))
			} else {
				require.Positive(t, hits.Load(), "standard/null control must still dispatch")
			}
		})
	}
}

func TestReview651CompatibleCyberRequiresOperatorTariff(t *testing.T) {
	for _, priced := range []bool{false, true} {
		t.Run(fmt.Sprintf("priced=%t", priced), func(t *testing.T) {
			const balance int64 = 100000
			xaiVideoSetup(t, balance, false)
			var hits atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chatcmpl-review651","object":"chat.completion","model":"gpt-6.2-cyber","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ack"}}],"usage":{"prompt_tokens":20,"completion_tokens":2,"total_tokens":22}}`)
			}))
			t.Cleanup(srv.Close)
			old := client.HTTPClient
			client.HTTPClient = srv.Client()
			t.Cleanup(func() { client.HTTPClient = old })
			var local *model.ModelConfigLocal
			if priced {
				local = &model.ModelConfigLocal{Ratio: 2 * billingratio.MilliTokensUsd, CompletionRatio: 4}
			}
			path, body := lyriaProtocolRequest("chat", false)
			c, w, id := protocolContext(t, channeltype.OpenAICompatible, "gpt-6.2-cyber", path, body, srv.URL, balance, 1, false, local)
			clearNativeSettledLedger(t, id)
			failure := relayLyriaProtocol(c, "chat")
			drainCriticalTasks(t)
			if !priced {
				require.NotNil(t, failure)
				require.Contains(t, failure.Error.Message, "explicit positive input and output pricing")
				require.Zero(t, hits.Load())
				require.Equal(t, balance, reloadUserQuota(t))
				require.Zero(t, consumeLogQuota(t, id))
				return
			}
			require.Nil(t, failure)
			require.EqualValues(t, 1, hits.Load())
			require.Contains(t, w.Body.String(), "ack")
			require.Equal(t, balance-28, reloadUserQuota(t))
			require.EqualValues(t, 28, consumeLogQuota(t, id))
		})
	}
}
