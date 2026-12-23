package controller

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// loopbackHandler sends every upstream request to handler, whatever host the channel
// is configured with. Parameters: t is the test and handler the provider.
func loopbackHandler(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	upstream := httptest.NewTLSServer(handler)
	t.Cleanup(upstream.Close)
	transport, ok := upstream.Client().Transport.(*http.Transport)
	require.True(t, ok)
	transport = transport.Clone()
	transport.TLSClientConfig.ServerName = "example.com" // the loopback certificate's name
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	previous := client.HTTPClient
	client.HTTPClient = &http.Client{Transport: transport}
	t.Cleanup(func() { client.HTTPClient = previous })
}

// serveProvider starts a local provider that the relay reaches by the returned base URL.
// Parameters: t is the test, which also ends the provider, and handler answers.
func serveProvider(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	previous := client.HTTPClient
	client.HTTPClient = server.Client()
	t.Cleanup(func() { client.HTTPClient = previous })
	return server.URL
}

// setVertexChannel gives the channel of a request a Vertex AI project in region and a
// cached access token. Parameters: t is the test and c the request context.
func setVertexChannel(t *testing.T, c *gin.Context, region string) {
	t.Helper()
	c.Set(ctxkey.Config, model.ChannelConfig{VertexAIProjectID: "project", Region: region})
	key := fmt.Sprintf("vertexai-token-%d", meta.GetByContext(c).ChannelId)
	vertexai.Cache.SetDefault(key, "fixture-token")
	t.Cleanup(func() { vertexai.Cache.Delete(key) })
}

// endRequest finishes a request as the relay loop does when no other channel can serve
// it. Parameters: t is the test and c the request context.
func endRequest(t *testing.T, c *gin.Context) {
	t.Helper()
	drainCriticalTasks(t)
	SettleTerminalRetainedReservation(c)
	drainCriticalTasks(t)
}

// googleAudioExchange is one recording sent to a native Google channel. Google counts
// 1,000 prompt tokens before the request and answers with receipt.
type googleAudioExchange struct {
	channel int
	path    string
	model   string
	stream  bool
	receipt string
	config  *model.ModelConfigLocal
}

// googleAudioRequests are the same request in the three client formats.
var googleAudioRequests = map[string]string{
	"/v1/chat/completions": `{"model":"alias","max_tokens":200,"stream":%t,"messages":[{"role":"user","content":[{"type":"text","text":"listen"},{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`,
	"/v1/responses":        `{"model":"alias","max_output_tokens":200,"stream":%t,"input":[{"role":"user","content":[{"type":"input_text","text":"listen"},{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`,
	"/v1/messages":         `{"model":"alias","max_tokens":200,"stream":%t,"messages":[{"role":"user","content":[{"type":"text","text":"listen"},{"type":"audio","source":{"type":"base64","media_type":"audio/wav","data":"AAAA"}}]}]}`,
}

// relay runs the exchange through the production helper of its path. Parameter t is
// the test. Returns: the reservation, the charge and the only consume log.
func (e googleAudioExchange) relay(t *testing.T) (held, charged int64, log model.Log) {
	t.Helper()
	const balance = int64(500_000_000)
	xaiVideoSetup(t, balance, false)
	loopbackHandler(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, ":countTokens") {
			_, _ = io.WriteString(w, `{"totalTokens":1000,"promptTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":900}]}`)
			return
		}
		body := `{"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"text":"answer"}]}}],"usageMetadata":` + e.receipt + `}`
		if e.stream {
			w.Header().Set("Content-Type", "text/event-stream")
			body = "data: " + body + "\n\n"
		}
		_, _ = io.WriteString(w, body)
	})
	base := "https://generativelanguage.googleapis.com"
	if e.channel == channeltype.VertextAI {
		base = ""
	}
	c, _, id := protocolContext(t, e.channel, e.model, e.path, fmt.Sprintf(googleAudioRequests[e.path], e.stream), base, balance, 1, false, e.config)
	if e.channel == channeltype.VertextAI {
		setVertexChannel(t, c, "global")
	}
	clearNativeSettledLedger(t, id)
	require.Nil(t, regionalEndpoint{path: e.path}.relay(c))
	drainCriticalTasks(t)
	charged = balance - reloadUserQuota(t)
	require.Equal(t, charged, requestCostQuota(t, id))
	logs := geminiSpeechLogs(t, id)
	require.Len(t, logs, 1)
	require.EqualValues(t, charged, logs[0].Quota)
	return c.GetInt64(ctxkey.PreConsumedQuotaAmount), charged, logs[0]
}

// TestNativeGoogleAudioInputPrice verifies that a recording costs Google's audio price
// on both Google routes, in every client format, and that the reservation uses the
// same price. gemini-2.5-flash costs $0.30 per 1M text tokens, $1.00 audio, $0.03
// cached text, $0.10 cached audio and $2.50 output, which is 0.15, 0.5, 0.015, 0.05 and
// 1.25 quota per token (https://cloud.google.com/vertex-ai/generative-ai/pricing).
// gemini-3.1-flash-lite costs $0.25, $0.50, $0.025, $0.05 and $1.50
// (https://ai.google.dev/gemini-api/docs/pricing).
func TestNativeGoogleAudioInputPrice(t *testing.T) {
	const receipt = `{"promptTokenCount":1000,"cachedContentTokenCount":200,"candidatesTokenCount":100,"totalTokenCount":1100,` +
		`"promptTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":900}],` +
		`"cacheTokensDetails":[{"modality":"TEXT","tokenCount":20},{"modality":"AUDIO","tokenCount":180}]}`
	for name, want := range map[string]int64{
		"gemini-2.5-flash":      507, // 80*0.15 + 720*0.5 + 20*0.015 + 180*0.05 + 100*1.25 = 506.3
		"gemini-3.1-flash-lite": 270, // 80*0.125 + 720*0.25 + 20*0.0125 + 180*0.025 + 100*0.75 = 269.75
	} {
		for _, channel := range []int{channeltype.Gemini, channeltype.VertextAI} {
			for path := range googleAudioRequests {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/channel=%d%s/stream=%t", name, channel, path, stream), func(t *testing.T) {
						held, charged, log := googleAudioExchange{channel: channel, path: path, model: name, stream: stream, receipt: receipt}.relay(t)
						require.Equal(t, want, charged)
						require.GreaterOrEqual(t, held, charged, "the reservation prices the recording as audio too")
						require.Equal(t, 1000, log.PromptTokens)
						require.Equal(t, 200, log.CachedPromptTokens)
						require.Equal(t, 100, log.CompletionTokens)
						require.NotContains(t, log.Metadata, "billing_estimated")
					})
				}
			}
		}
	}
}

// TestNativeGoogleAudioWithoutBreakdown verifies the price of a recording when Google's
// receipt does not say which tokens are audio: the split that Google counted before the
// request applies to the same prompt, and otherwise the dearest price does, labelled.
func TestNativeGoogleAudioWithoutBreakdown(t *testing.T) {
	for _, tc := range []struct {
		name, receipt string
		charge        int64
		label         string
	}{
		{"counted before the request", `{"promptTokenCount":1000,"candidatesTokenCount":100,"totalTokenCount":1100}`, 590, ""},                                                                              // 100*0.15 + 900*0.5 + 125
		{"another prompt", `{"promptTokenCount":1200,"candidatesTokenCount":100,"totalTokenCount":1300}`, 725, audioUnattributedLabel},                                                                      // 1200*0.5 + 125
		{"impossible breakdown", `{"promptTokenCount":1000,"candidatesTokenCount":100,"totalTokenCount":1100,"promptTokensDetails":[{"modality":"AUDIO","tokenCount":2000}]}`, 625, audioUnattributedLabel}, // 1000*0.5 + 125
		// 900 audio tokens, of which the cache holds none: 200 cached text tokens are
		// impossible, so the cache holds at least 100 audio tokens.
		{"cache split absent", `{"promptTokenCount":1000,"cachedContentTokenCount":200,"candidatesTokenCount":100,"totalTokenCount":1100,"promptTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":900}]}`, 532, "audio_cache_split_unknown_at_highest_price"},
	} {
		for path := range googleAudioRequests {
			t.Run(tc.name+path, func(t *testing.T) {
				_, charged, log := googleAudioExchange{channel: channeltype.Gemini, path: path, model: "gemini-2.5-flash", receipt: tc.receipt}.relay(t)
				require.Equal(t, tc.charge, charged)
				if tc.label == "" {
					require.NotContains(t, log.Metadata, "billing_estimated")
				} else {
					require.Equal(t, tc.label, log.Metadata["billing_estimate_reason"])
				}
			})
		}
	}
}

// TestNativeGoogleAudioChannelPrice verifies that an operator's audio price replaces
// the published one, and that a channel price without audio keeps the published ratio.
func TestNativeGoogleAudioChannelPrice(t *testing.T) {
	const receipt = `{"promptTokenCount":1000,"candidatesTokenCount":100,"totalTokenCount":1100,"promptTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":900}]}`
	for _, tc := range []struct {
		name   string
		config model.ModelConfigLocal
		charge int64
	}{
		{"own audio ratio", model.ModelConfigLocal{Ratio: 1, CompletionRatio: 2, Audio: &model.AudioPricingLocal{PromptRatio: 4}}, 100 + 900*4 + 200},
		{"text price only", model.ModelConfigLocal{Ratio: 3, CompletionRatio: 2}, 300 + 9000 + 600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held, charged, _ := googleAudioExchange{channel: channeltype.Gemini, path: "/v1/chat/completions", model: "gemini-2.5-flash", receipt: receipt, config: &tc.config}.relay(t)
			require.Equal(t, tc.charge, charged)
			require.GreaterOrEqual(t, held, charged)
		})
	}
}

// audioUnattributedLabel marks tokens of an unknown modality at the audio price.
const audioUnattributedLabel = "unattributed_tokens_at_audio_price"
