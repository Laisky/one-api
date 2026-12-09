package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// cloudflareWireCapture is one upstream request observed by the fake
// Cloudflare Workers AI server.
type cloudflareWireCapture struct {
	Path string
	Body map[string]any
}

// TestCloudflareRelaySendsResolvedOutputLimit drives Chat Completions,
// legacy Completions and Embeddings through RelayTextHelper to a Cloudflare
// channel backed by a fake Workers AI server and inspects the bytes it
// receives. When the client sets no output limit, Chat and Completions must
// carry the gateway-resolved limit, min(model maximum output,
// DEFAULT_MAX_TOKEN), as max_tokens: the catalog maximum (256 for Llama Guard)
// and a channel max_tokens override (777) both differ from DEFAULT_MAX_TOKEN,
// so a raw default cannot pass for the resolved one. Explicit client limits
// are forwarded untouched, and Embeddings never receive an output limit.
func TestCloudflareRelaySendsResolvedOutputLimit(t *testing.T) {
	const (
		catalogModel  = "@cf/meta/llama-guard-3-8b"
		catalogLimit  = 256
		overrideModel = "@cf/meta/llama-3.1-8b-instruct-fp8-fast"
		overrideLimit = 777
	)
	require.NotEqual(t, catalogLimit, config.DefaultMaxToken)
	require.NotEqual(t, overrideLimit, config.DefaultMaxToken)
	override := &model.ModelConfigLocal{MaxTokens: overrideLimit}

	for _, tc := range []struct {
		name, path, actual, body string
		local                    *model.ModelConfigLocal
		wantPath                 string
		// wantMaxTokens is the expected max_tokens; 0 means the key is absent.
		wantMaxTokens int
		// wantMaxCompletionTokens is the expected max_completion_tokens; 0 means absent.
		wantMaxCompletionTokens int
	}{
		{name: "chat_omitted_catalog_limit", path: "/v1/chat/completions", actual: catalogModel,
			body: `{"model":"alias","messages":[{"role":"user","content":"hi"}]}`, wantPath: "/v1/chat/completions", wantMaxTokens: catalogLimit},
		{name: "chat_omitted_channel_limit", path: "/v1/chat/completions", actual: overrideModel, local: override,
			body: `{"model":"alias","messages":[{"role":"user","content":"hi"}]}`, wantPath: "/v1/chat/completions", wantMaxTokens: overrideLimit},
		{name: "chat_client_max_tokens", path: "/v1/chat/completions", actual: catalogModel,
			body: `{"model":"alias","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`, wantPath: "/v1/chat/completions", wantMaxTokens: 32},
		{name: "chat_client_max_completion_tokens", path: "/v1/chat/completions", actual: catalogModel,
			body: `{"model":"alias","max_completion_tokens":40,"messages":[{"role":"user","content":"hi"}]}`, wantPath: "/v1/chat/completions", wantMaxCompletionTokens: 40},
		// A zero max_completion_tokens sets no limit: the default replaces it.
		{name: "chat_zero_max_completion_tokens", path: "/v1/chat/completions", actual: catalogModel,
			body: `{"model":"alias","max_completion_tokens":0,"messages":[{"role":"user","content":"hi"}]}`, wantPath: "/v1/chat/completions", wantMaxTokens: catalogLimit},
		{name: "completions_omitted_catalog_limit", path: "/v1/completions", actual: catalogModel,
			body: `{"model":"alias","prompt":"hi"}`, wantPath: "/v1/chat/completions", wantMaxTokens: catalogLimit},
		{name: "completions_omitted_channel_limit", path: "/v1/completions", actual: overrideModel, local: override,
			body: `{"model":"alias","prompt":"hi"}`, wantPath: "/v1/chat/completions", wantMaxTokens: overrideLimit},
		{name: "completions_client_max_tokens", path: "/v1/completions", actual: catalogModel,
			body: `{"model":"alias","max_tokens":32,"prompt":"hi"}`, wantPath: "/v1/chat/completions", wantMaxTokens: 32},
		{name: "embeddings_no_output_limit", path: "/v1/embeddings", actual: "@cf/baai/bge-m3",
			body: `{"model":"alias","input":"hi"}`, wantPath: "/v1/embeddings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance = int64(10_000_000)
			xaiVideoSetup(t, balance, false)
			captures := make(chan cloudflareWireCapture, 1)
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				capture := cloudflareWireCapture{Path: r.URL.Path}
				_ = json.Unmarshal(raw, &capture.Body)
				captures <- capture
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/v1/chat/completions"):
					_, _ = io.WriteString(w, `{"id":"chatcmpl-cf","object":"chat.completion","created":1,"model":"`+tc.actual+`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
				case strings.HasSuffix(r.URL.Path, "/v1/embeddings"):
					_, _ = io.WriteString(w, `{"object":"list","model":"`+tc.actual+`","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":2,"total_tokens":2}}`)
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"error":{"message":"unexpected Cloudflare endpoint"}}`)
				}
			}))
			t.Cleanup(upstream.Close)
			previousClient := client.HTTPClient
			client.HTTPClient = upstream.Client()
			t.Cleanup(func() { client.HTTPClient = previousClient })

			c, _, _ := protocolContext(t, channeltype.Cloudflare, tc.actual, tc.path, tc.body, upstream.URL, balance, 1, false, tc.local)
			c.Set(ctxkey.Config, model.ChannelConfig{UserID: "cf-account"})
			apiErr := RelayTextHelper(c)
			drainCriticalTasks(t)
			require.Nil(t, apiErr)

			var capture cloudflareWireCapture
			select {
			case capture = <-captures:
			default:
				require.FailNow(t, "the Cloudflare upstream was never called")
			}
			require.Equal(t, "/client/v4/accounts/cf-account/ai"+tc.wantPath, capture.Path)
			require.NotNil(t, capture.Body, "upstream body must be a JSON object")
			require.Equal(t, tc.actual, capture.Body["model"])
			wireBody, err := json.Marshal(capture.Body)
			require.NoError(t, err)
			t.Logf("upstream body: %s", wireBody)

			if tc.wantMaxTokens == 0 {
				require.NotContains(t, capture.Body, "max_tokens")
			} else {
				require.Contains(t, capture.Body, "max_tokens")
				require.EqualValues(t, tc.wantMaxTokens, capture.Body["max_tokens"])
			}
			if tc.wantMaxCompletionTokens == 0 {
				require.NotContains(t, capture.Body, "max_completion_tokens")
			} else {
				require.EqualValues(t, tc.wantMaxCompletionTokens, capture.Body["max_completion_tokens"])
			}
		})
	}
}
