package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// geminiSpeechFixture routes one speech request to a local provider and returns its
// context and request ID. Parameters: t is the test handle, balance the starting
// quota, stream selects the event stream, limit is the output token limit, and
// handler is the provider.
func geminiSpeechFixture(t *testing.T, balance int64, stream bool, limit int, handler http.HandlerFunc) (*gin.Context, string) {
	t.Helper()
	xaiVideoSetup(t, balance, false)
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	previous := client.HTTPClient
	client.HTTPClient = server.Client()
	t.Cleanup(func() { client.HTTPClient = previous })
	format := ""
	if stream {
		format = `,"stream_format":"sse"`
	}
	// The transcript has 22 characters: 2.2 seconds of slow speech, 55 audio tokens.
	body := fmt.Sprintf(`{"model":"alias","input":"Hello, this is a test.","voice":"Kore","response_format":"pcm"%s,"gemini":{"max_output_tokens":%d}}`, format, limit)
	c, _, id := protocolContext(t, channeltype.Gemini, "gemini-3.8-flash-tts", "/v1/audio/speech", body, server.URL, balance, 1, false, nil)
	meta.GetByContext(c).StartTime = time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	return c, id
}

// geminiSpeechLogs returns the consume logs of request id. Parameter t is the test
// handle.
func geminiSpeechLogs(t *testing.T, id string) []model.Log {
	t.Helper()
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Find(&logs).Error)
	return logs
}

// TestGeminiSpeechSettlesEveryAnswer verifies what a response with status 200 costs
// when the client gets no usable speech. Prices of gemini-3.8-flash-tts until December
// 31, 2026: 0.25 quota per input, 0.0625 per cached and 4.5 per audio token. Google
// states which stopped responses it bills:
// https://ai.google.dev/gemini-api/docs/billing#am-i-charged-for-failed-requests
func TestGeminiSpeechSettlesEveryAnswer(t *testing.T) {
	audio := func(finish, usage string) string {
		return `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/L16;rate=24000","data":"` +
			base64.StdEncoding.EncodeToString(make([]byte, 1920)) + `"}}]},"finishReason":"` + finish + `"}]` + usage + `}`
	}
	silent := func(finish, usage string) string {
		return `{"candidates":[{"finishReason":"` + finish + `"}]` + usage + `}`
	}
	const (
		used    = `,"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":30}`
		first   = `,"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":1}`
		cached  = `,"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":30,"cachedContentTokenCount":40}`
		noInput = `,"usageMetadata":{"candidatesTokenCount":1}`
		// 8 input tokens and 55 audio tokens for 2.2 seconds of speech.
		estimate = int64(250)
	)
	for _, tc := range []struct {
		name string
		// events is the body, or the events of a stream when there are several.
		events      []string
		contentType string
		limit       int
		charge      int64
		prompt      int
		output      int
		label       string
	}{
		{name: "safety stop bills the input", events: []string{silent("SAFETY", used)}, charge: 25, prompt: 100},
		{name: "safety stop bills cached input at its rate", events: []string{silent("SAFETY", cached)}, charge: 18, prompt: 100},
		{name: "safety stop after audio", events: []string{audio("", first), silent("SAFETY", used)}, charge: 30, prompt: 100, output: 1},
		{name: "safety stop without usage", events: []string{silent("SAFETY", "")}, charge: 2, prompt: 8, label: "audio_usage_not_reported"},
		{name: "blocked prompt is not billed", events: []string{`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}` + used + `}`}},
		{name: "other stop is not billed", events: []string{silent("RECITATION", used)}},
		{name: "other stop after audio", events: []string{audio("", first), silent("OTHER", used)}, charge: 30, prompt: 100, output: 1},
		{name: "provider error is not billed", events: []string{`{"error":{"code":503,"message":"private-input"}}`}},
		{name: "text instead of audio", events: []string{`{"candidates":[{"content":{"parts":[{"text":"private-input"}]},"finishReason":"STOP"}]` + used + `}`}, charge: 160, prompt: 100, output: 30},
		{name: "undecodable audio", events: []string{strings.Replace(audio("STOP", used), "audio/L16;rate=24000", "audio/mpeg", 1)}, charge: 160, prompt: 100, output: 30},
		{name: "thinking tokens are output", events: []string{audio("STOP", `,"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":1,"thoughtsTokenCount":29}`)}, charge: 160, prompt: 100, output: 30},
		{name: "more output than the limit", events: []string{audio("STOP", used)}, limit: 10, charge: 160, prompt: 100, output: 30, label: "audio_usage_incomplete"},
		{name: "audio without input count", events: []string{audio("STOP", noInput)}, charge: 7, prompt: 8, output: 1, label: "audio_usage_not_reported"},
		{name: "empty answer", events: []string{`{"candidates":[]}`}, charge: estimate, prompt: 8, output: 55, label: "audio_usage_not_reported"},
		{name: "empty answer within the output limit", events: []string{`{"candidates":[]}`}, limit: 10, charge: 47, prompt: 8, output: 10, label: "audio_usage_not_reported"},
		{name: "truncated body", events: []string{`{"candidates":[{"content"`}, charge: estimate, prompt: 8, output: 55, label: "audio_usage_not_reported"},
		{name: "wrong content type", events: []string{`<html></html>`}, contentType: "text/html", charge: estimate, prompt: 8, output: 55, label: "audio_usage_not_reported"},
		{name: "usage under a wrong content type", events: []string{audio("STOP", used)}, contentType: "text/plain", charge: 160, prompt: 100, output: 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance = int64(100000)
			stream := len(tc.events) > 1
			body, contentType := tc.events[0], "application/json"
			if stream {
				body, contentType = "data: "+strings.Join(tc.events, "\n\ndata: ")+"\n\n", "text/event-stream"
			}
			if tc.contentType != "" {
				contentType = tc.contentType
			}
			if tc.limit == 0 {
				tc.limit = 1000
			}
			c, id := geminiSpeechFixture(t, balance, stream, tc.limit, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", contentType)
				_, _ = io.WriteString(w, body)
			})
			apiErr := RelayAudioHelper(c, relaymode.AudioSpeech)
			drainCriticalTasks(t)
			if tc.name == "thinking tokens are output" || tc.name == "audio without input count" {
				require.Nil(t, apiErr)
			} else {
				require.NotNil(t, apiErr)
				require.NotContains(t, apiErr.Message, "private-input")
			}
			require.Equal(t, balance-tc.charge, reloadUserQuota(t))
			require.Equal(t, tc.charge, requestCostQuota(t, id))
			require.Equal(t, tc.charge > 0, c.GetBool(adaptor.AudioReceiptAcceptedKey), "exactly the paid answers are never replayed")
			logs := geminiSpeechLogs(t, id)
			require.Len(t, logs, 1)
			require.EqualValues(t, tc.charge, logs[0].Quota)
			require.Equal(t, tc.prompt, logs[0].PromptTokens)
			require.Equal(t, tc.output, logs[0].CompletionTokens)
			if tc.label == "" {
				require.NotContains(t, logs[0].Metadata, "billing_estimate_reason")
			} else {
				require.Equal(t, tc.label, logs[0].Metadata["billing_estimate_reason"])
			}
		})
	}
}

// TestGeminiSpeechLostAnswer verifies the books after a failed round trip: a request
// that never left is free, and one that Google may have worked on costs its estimate,
// not the whole output limit, also when another channel takes the request over.
func TestGeminiSpeechLostAnswer(t *testing.T) {
	const balance = int64(100000)
	hangUp := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	t.Run("published", func(t *testing.T) {
		c, id := geminiSpeechFixture(t, balance, false, 1000, hangUp)
		require.NotNil(t, RelayAudioHelper(c, relaymode.AudioSpeech))
		drainCriticalTasks(t)
		SettleTerminalRetainedReservation(c)
		drainCriticalTasks(t)
		require.Equal(t, balance-250, reloadUserQuota(t))
		require.EqualValues(t, 250, requestCostQuota(t, id))
		var token model.Token
		require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
		require.EqualValues(t, 250, token.UsedQuota)
		logs := geminiSpeechLogs(t, id)
		require.Len(t, logs, 1)
		require.EqualValues(t, 250, logs[0].Quota)
		require.Equal(t, "retained_reservation_do_request_failed", logs[0].Metadata["billing_estimate_reason"])
	})
	t.Run("charged once when another channel takes over", func(t *testing.T) {
		c, id := geminiSpeechFixture(t, balance, false, 1000, hangUp)
		require.NotNil(t, RelayAudioHelper(c, relaymode.AudioSpeech))
		drainCriticalTasks(t)
		require.Less(t, reloadUserQuota(t), balance-250, "control: the hold covers the whole output limit")
		ResetPerAttemptBillingForRetry(gmw.Ctx(c), c)
		drainCriticalTasks(t)
		SettleTerminalRetainedReservation(c)
		drainCriticalTasks(t)
		require.Equal(t, balance-250, reloadUserQuota(t))
		require.EqualValues(t, 250, requestCostQuota(t, id))
		logs := geminiSpeechLogs(t, id)
		require.Len(t, logs, 1)
		require.EqualValues(t, 250, logs[0].Quota)
		require.Equal(t, "abandoned_attempt_connection_lost", logs[0].Metadata["billing_estimate_reason"])
	})
	t.Run("never sent", func(t *testing.T) {
		c, id := geminiSpeechFixture(t, balance, false, 1000, hangUp)
		client.HTTPClient = &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return nil, io.ErrClosedPipe }}}
		require.NotNil(t, RelayAudioHelper(c, relaymode.AudioSpeech))
		drainCriticalTasks(t)
		SettleTerminalRetainedReservation(c)
		drainCriticalTasks(t)
		require.False(t, c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded))
		require.Equal(t, balance, reloadUserQuota(t))
		require.Zero(t, requestCostQuota(t, id))
	})
}

// TestVertexSpeechBillsFilteredInput verifies that Vertex AI, unlike the Gemini API,
// charges the input of a blocked prompt
// (https://cloud.google.com/vertex-ai/generative-ai/pricing), and no server error.
func TestVertexSpeechBillsFilteredInput(t *testing.T) {
	const balance = int64(100000)
	for _, tc := range []struct {
		name   string
		status int
		charge int64
	}{{"blocked prompt", http.StatusOK, 200}, {"server error", http.StatusServiceUnavailable, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			loopbackHandler(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":100}}`)
			})
			c, _, id := protocolContext(t, channeltype.VertextAI, "gemini-3.8-flash-tts", "/v1/audio/speech", `{"model":"alias","input":"hello","voice":"Kore","response_format":"pcm"}`,
				"", balance, 1, false, &model.ModelConfigLocal{Ratio: 2, CompletionRatio: 2})
			c.Set(ctxkey.Config, model.ChannelConfig{VertexAIProjectID: "project", Region: "global"})
			key := fmt.Sprintf("vertexai-token-%d", meta.GetByContext(c).ChannelId)
			vertexai.Cache.SetDefault(key, "fixture-token")
			t.Cleanup(func() { vertexai.Cache.Delete(key) })
			require.NotNil(t, RelayAudioHelper(c, relaymode.AudioSpeech))
			drainCriticalTasks(t)
			SettleTerminalRetainedReservation(c)
			drainCriticalTasks(t)
			require.Equal(t, balance-tc.charge, reloadUserQuota(t))
			require.Equal(t, tc.charge, requestCostQuota(t, id))
		})
	}
}

// TestVertexSpeechOutputLimit verifies that speech on Vertex AI works: Vertex answers
// 400 to every maxOutputTokens of a TTS model, so a request carries none, and a limit
// that the caller sets is refused instead of being ignored. The reservation still covers
// the longest answer of the model.
func TestVertexSpeechOutputLimit(t *testing.T) {
	const balance = int64(1000000)
	for _, tc := range []struct {
		name, extra string
		status      int
		charge      int64
	}{
		{name: "no limit", status: http.StatusOK, charge: 320},
		{name: "caller limit", extra: `,"gemini":{"max_output_tokens":512}`, status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			var calls, during atomic.Int64
			loopbackHandler(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var user model.User
				if err := model.DB.First(&user, fallbackUserID).Error; err == nil {
					during.Store(user.Quota)
				}
				w.Header().Set("Content-Type", "application/json")
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(strings.ToLower(string(body)), "maxoutputtokens") {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"code":400,"message":"Request contains an invalid argument.","status":"INVALID_ARGUMENT"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/L16;rate=24000","data":"`+
					base64.StdEncoding.EncodeToString(make([]byte, 1920))+`"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":30}}`)
			})
			c, w, id := protocolContext(t, channeltype.VertextAI, "gemini-3.8-flash-tts", "/v1/audio/speech",
				`{"model":"alias","input":"hello","voice":"Kore","response_format":"pcm"`+tc.extra+`}`,
				"", balance, 1, false, &model.ModelConfigLocal{Ratio: 2, CompletionRatio: 2})
			c.Set(ctxkey.Config, model.ChannelConfig{VertexAIProjectID: "project", Region: "global"})
			key := fmt.Sprintf("vertexai-token-%d", meta.GetByContext(c).ChannelId)
			vertexai.Cache.SetDefault(key, "fixture-token")
			t.Cleanup(func() { vertexai.Cache.Delete(key) })
			apiErr := RelayAudioHelper(c, relaymode.AudioSpeech)
			drainCriticalTasks(t)
			require.Equal(t, balance-tc.charge, reloadUserQuota(t))
			if tc.status != http.StatusOK {
				require.NotNil(t, apiErr)
				require.Equal(t, tc.status, apiErr.StatusCode)
				require.False(t, apiErr.FromUpstream, "the gateway knows that Vertex refuses it")
				require.Contains(t, apiErr.Message, "max_output_tokens")
				require.Zero(t, calls.Load())
				return
			}
			require.Nil(t, apiErr)
			require.Len(t, w.Body.Bytes(), 1920)
			require.Equal(t, tc.charge, requestCostQuota(t, id))
			// 8,192 input tokens and 16,384 audio tokens.
			require.EqualValues(t, balance-8192*2-16384*4, during.Load())
		})
	}
}

// TestOlderGeminiSpeechModels verifies speech of the models before Gemini 3.8 through
// each API, whole and in pieces. The provider here refuses what Google refuses: a stream
// of the 2.5 models on the Gemini API, whose client then gets the whole answer in
// pieces, and an output limit on Vertex AI.
func TestOlderGeminiSpeechModels(t *testing.T) {
	const balance = int64(1000000)
	pcm := bytes.Repeat([]byte{1, 2}, 960)
	receipt := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/L16;codec=pcm;rate=24000","data":"` +
		base64.StdEncoding.EncodeToString(pcm) + `"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":30}}`
	for _, tc := range []struct {
		model    string
		channel  int
		unary    bool
		expected int64
	}{
		// 100 input and 30 audio tokens at $1/$20 or $0.50/$10.
		{model: "gemini-3.1-flash-tts-preview", channel: channeltype.Gemini, expected: 350},
		{model: "gemini-2.5-flash-preview-tts", channel: channeltype.Gemini, unary: true, expected: 175},
		{model: "gemini-2.5-pro-preview-tts", channel: channeltype.GeminiOpenAICompatible, unary: true, expected: 350},
		{model: "gemini-3.1-flash-tts-preview", channel: channeltype.VertextAI, expected: 350},
		{model: "gemini-2.5-flash-tts", channel: channeltype.VertextAI, expected: 175},
		{model: "gemini-2.5-pro-tts", channel: channeltype.VertextAI, expected: 350},
		{model: "gemini-2.5-flash-lite-preview-tts", channel: channeltype.VertextAI, expected: 175},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%d/%t", tc.model, tc.channel, stream), func(t *testing.T) {
				xaiVideoSetup(t, balance, false)
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					streaming := strings.HasSuffix(r.URL.Path, ":streamGenerateContent")
					w.Header().Set("Content-Type", "application/json")
					if !strings.Contains(r.URL.Path, "/models/"+tc.model+":") || !strings.Contains(string(body), `"text":"Say sadly: Hello."`) ||
						strings.Contains(string(body), "metadata") || streaming && tc.unary ||
						strings.Contains(string(body), "maxOutputTokens") == (tc.channel == channeltype.VertextAI) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if streaming {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: "+receipt+"\n\n")
						return
					}
					_, _ = io.WriteString(w, receipt)
				}))
				t.Cleanup(server.Close)
				previous := client.HTTPClient
				client.HTTPClient = server.Client()
				t.Cleanup(func() { client.HTTPClient = previous })
				format := ""
				if stream {
					format = `,"stream_format":"sse"`
				}
				c, w, id := protocolContext(t, tc.channel, tc.model, "/v1/audio/speech",
					`{"model":"alias","input":"Hello.","voice":"Kore","instructions":"Say sadly","response_format":"pcm"`+format+`}`, server.URL, balance, 1, false, nil)
				if tc.channel == channeltype.VertextAI {
					c.Set(ctxkey.Config, model.ChannelConfig{VertexAIProjectID: "project", Region: "us-central1"})
					key := fmt.Sprintf("vertexai-token-%d", meta.GetByContext(c).ChannelId)
					vertexai.Cache.SetDefault(key, "fixture-token")
					t.Cleanup(func() { vertexai.Cache.Delete(key) })
				}
				apiErr := RelayAudioHelper(c, relaymode.AudioSpeech)
				drainCriticalTasks(t)
				require.Nil(t, apiErr)
				if stream {
					require.Contains(t, w.Body.String(), base64.StdEncoding.EncodeToString(pcm))
					require.Equal(t, 1, strings.Count(w.Body.String(), "event: speech.audio.done"))
				} else {
					require.Equal(t, pcm, w.Body.Bytes())
				}
				require.Equal(t, balance-tc.expected, reloadUserQuota(t))
				require.Equal(t, tc.expected, requestCostQuota(t, id))
			})
		}
	}
}

// firstWriteSignal reports when the client receives its first bytes.
type firstWriteSignal struct {
	gin.ResponseWriter
	signal func()
}

// Write sends data and then reports it. Parameter data is the body part. Returns:
// the result of the wrapped writer.
func (w *firstWriteSignal) Write(data []byte) (int, error) {
	defer w.signal()
	return w.ResponseWriter.Write(data)
}

// TestGeminiSpeechCancelledStream verifies that a stream the client leaves before its
// first chunk is free, as Google documents, and that a later cancellation pays for the
// audio that arrived.
func TestGeminiSpeechCancelledStream(t *testing.T) {
	const balance = int64(100000)
	for _, tc := range []struct {
		name          string
		headers       bool
		chunk, charge int64
	}{
		{name: "before the response"},
		{name: "before the first chunk", headers: true},
		// 8 input tokens and one audio token.
		{name: "after audio", headers: true, chunk: 1, charge: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reached := make(chan struct{})
			c, id := geminiSpeechFixture(t, balance, true, 1000, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if tc.headers {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if tc.chunk > 0 {
						_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/L16","data":"`+
							base64.StdEncoding.EncodeToString(make([]byte, 1920))+`"}}]}}]}`+"\n\n")
					}
					w.(http.Flusher).Flush()
				}
				if tc.chunk == 0 {
					close(reached)
				}
				<-r.Context().Done()
			})
			ctx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			if tc.chunk > 0 {
				c.Writer = &firstWriteSignal{ResponseWriter: c.Writer, signal: sync.OnceFunc(func() { close(reached) })}
			}
			go func() {
				<-reached
				// Let the response headers arrive before the client leaves.
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()
			require.NotNil(t, RelayAudioHelper(c, relaymode.AudioSpeech))
			drainCriticalTasks(t)
			SettleTerminalRetainedReservation(c)
			drainCriticalTasks(t)
			require.Equal(t, balance-tc.charge, reloadUserQuota(t))
			require.Equal(t, tc.charge, requestCostQuota(t, id))
		})
	}
}

// TestGeminiSpeechReservesForEveryUser verifies that an account with a large balance
// holds the output budget too, so that a failed settlement cannot make speech free.
func TestGeminiSpeechReservesForEveryUser(t *testing.T) {
	const balance = int64(1000000000)
	var during atomic.Int64
	c, id := geminiSpeechFixture(t, balance, false, 1000, func(w http.ResponseWriter, r *http.Request) {
		var user model.User
		if err := model.DB.First(&user, fallbackUserID).Error; err == nil {
			during.Store(user.Quota)
		}
		w.WriteHeader(http.StatusBadRequest)
	})
	require.NotNil(t, RelayAudioHelper(c, relaymode.AudioSpeech))
	drainCriticalTasks(t)
	// 8,192 input tokens and 1,000 audio tokens.
	require.EqualValues(t, balance-2048-4500, during.Load())
	require.Equal(t, balance, reloadUserQuota(t), "a rejected request is refunded")
	require.Zero(t, requestCostQuota(t, id))
}
