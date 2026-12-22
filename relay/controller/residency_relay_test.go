package controller

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// loopbackProvider answers every upstream request with one body, whatever host the
// channel is configured with. Parameters: t is the test, and contentType and body
// are the provider's 200 answer. Returns: a function that returns the last request body.
func loopbackProvider(t *testing.T, contentType, body string) (received func() string) {
	t.Helper()
	var last atomic.Value
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, _ := io.ReadAll(r.Body)
		last.Store(string(request))
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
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
	return func() string {
		request, _ := last.Load().(string)
		return request
	}
}

// regionalEndpoint is one paid request that OpenAI serves on regional hosts.
type regionalEndpoint struct {
	name, path, model string
	// channel is the channel type, OpenAI when zero.
	channel int
	// exempt is a model released before the surcharge that the same request uses.
	exempt string
	// body is the client request; form sends the transcription upload instead.
	body string
	form bool
	// config prices the model on the channel; nil uses OpenAI's catalog.
	config *model.ModelConfigLocal
	// contentType and response are the provider's answer.
	contentType, response string
}

// relay sends the request through the production helper of its endpoint. Parameters:
// c is the prepared request. Returns: the relay error.
func (e regionalEndpoint) relay(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	switch mode := relaymode.GetByPath(e.path); mode {
	case relaymode.ImagesGenerations, relaymode.ImagesEdits:
		return RelayImageHelper(c, mode)
	case relaymode.AudioSpeech, relaymode.AudioTranscription, relaymode.AudioTranslation:
		return RelayAudioHelper(c, mode)
	case relaymode.Videos:
		return RelayVideoHelper(c)
	case relaymode.ResponseAPI:
		return RelayResponseAPIHelper(c)
	case relaymode.ClaudeMessages:
		return RelayClaudeMessagesHelper(c)
	default:
		return RelayTextHelper(c)
	}
}

// regionalEndpoints lists every HTTP endpoint one-api meters on an OpenAI channel.
func regionalEndpoints() []regionalEndpoint {
	const asJSON, asEvents = "application/json", "text/event-stream"
	const imageUsage = `{"input_tokens":1100,"input_tokens_details":{"text_tokens":100,"image_tokens":1000},"output_tokens":4000,"output_tokens_details":{"image_tokens":4000,"text_tokens":0},"total_tokens":5100}`
	const usage = `"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`
	perSecond := &model.ModelConfigLocal{Video: &model.VideoPricingLocal{PerSecondUsd: 0.1}}
	response := func(output, extra string) string {
		return `{"id":"resp","object":"response","status":"completed","model":"gpt-6-sol","output":[` + output + `],"usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}` + extra + `}`
	}
	return []regionalEndpoint{
		{name: "chat", path: "/v1/chat/completions", model: "gpt-6-sol", exempt: "gpt-4.1", contentType: asJSON, response: response("", ""),
			body: `{"model":"alias","messages":[{"role":"user","content":"hi"}],"max_tokens":128}`},
		{name: "messages", path: "/v1/messages", model: "gpt-6-sol", exempt: "gpt-4.1", contentType: asJSON, response: response("", ""),
			body: `{"model":"alias","messages":[{"role":"user","content":"hi"}],"max_tokens":128}`},
		{name: "responses", path: "/v1/responses", model: "gpt-6-sol", exempt: "gpt-4.1", contentType: asJSON, response: response("", ""),
			body: `{"model":"alias","input":"hi","max_output_tokens":128}`},
		{name: "responses web search", path: "/v1/responses", model: "gpt-6-sol", exempt: "gpt-4.1", contentType: asJSON,
			response: response(`{"id":"ws1","type":"web_search_call","status":"completed","action":{"type":"search","query":"q"}}`, ""),
			body:     `{"model":"alias","input":"hi","max_output_tokens":128,"tools":[{"type":"web_search"}]}`},
		{name: "responses image tool", path: "/v1/responses", model: "gpt-6-sol", contentType: asJSON,
			response: response(`{"id":"ig1","type":"image_generation_call","status":"completed"}`, `,"tool_usage":{"image_gen":`+imageUsage+`}`),
			body:     `{"model":"alias","input":"hi","max_output_tokens":128,"tools":[{"type":"image_generation"}]}`},
		{name: "chat web search", path: "/v1/chat/completions", model: "gpt-6-sol", contentType: asJSON,
			response: response(`{"id":"ws1","type":"web_search_call","status":"completed","action":{"type":"search","query":"q"}}`, ""),
			body:     `{"model":"alias","messages":[{"role":"user","content":"hi"}],"max_tokens":128,"web_search_options":{}}`},
		{name: "completions", path: "/v1/completions", model: "gpt-6-instruct", exempt: "gpt-3.5-turbo-instruct", config: &model.ModelConfigLocal{Ratio: 2, CompletionRatio: 4},
			body: `{"model":"alias","prompt":"hi","max_tokens":128}`, contentType: asJSON,
			response: `{"id":"cmpl","object":"text_completion","model":"m","choices":[{"index":0,"text":"ack","finish_reason":"stop"}],` + usage + `}`},
		{name: "embeddings", path: "/v1/embeddings", model: "text-embedding-4-large", exempt: "text-embedding-3-large", config: &model.ModelConfigLocal{Ratio: 2},
			body: `{"model":"alias","input":"` + strings.Repeat("word ", 900) + `"}`, contentType: asJSON,
			response: `{"object":"list","model":"m","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":1000,"total_tokens":1000}}`},
		{name: "moderations", path: "/v1/moderations", model: "moderation-next", exempt: "text-moderation-latest", config: &model.ModelConfigLocal{Ratio: 2},
			body: `{"model":"alias","input":"` + strings.Repeat("word ", 900) + `"}`, contentType: asJSON,
			response: `{"id":"modr","model":"m","results":[{"flagged":false}],"usage":{"prompt_tokens":1000,"total_tokens":1000}}`},
		{name: "image tokens", path: "/v1/images/generations", model: "gpt-image-2.6-sunburst", exempt: "gpt-image-1", contentType: asJSON,
			body:     `{"model":"alias","prompt":"a cat","size":"1024x1024","quality":"high"}`,
			config:   &model.ModelConfigLocal{Image: &model.ImagePricingLocal{PricePerImageUsd: 0.5}},
			response: `{"created":1,"data":[{"b64_json":"AQ=="}],"usage":` + imageUsage + `}`},
		{name: "image edit", path: "/v1/images/edits", model: "gpt-image-2.6-sunburst", contentType: asJSON,
			body:     `{"model":"alias","prompt":"a cat","size":"1024x1024","quality":"high","images":[{"file_id":"file-123"}]}`,
			config:   &model.ModelConfigLocal{Image: &model.ImagePricingLocal{PricePerImageUsd: 0.5}},
			response: `{"created":1,"data":[{"b64_json":"AQ=="}],"usage":` + imageUsage + `}`},
		{name: "image without a receipt", path: "/v1/images/generations", model: "gpt-image-2.6-sunburst", contentType: asJSON,
			body: `{"model":"alias","prompt":"a cat","size":"1024x1024","quality":"high"}`, response: `{"created":1,"data":[{"b64_json":"AQ=="}]}`},
		{name: "image stream", path: "/v1/images/generations", model: "gpt-image-2.6-sunburst", contentType: asEvents,
			body:     `{"model":"alias","prompt":"a cat","size":"1024x1024","quality":"high","stream":true}`,
			response: "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"AQ==\",\"usage\":" + imageUsage + "}\n\n"},
		{name: "image per render", path: "/v1/images/generations", model: "image-next", exempt: "dall-e-3", contentType: asJSON,
			config: &model.ModelConfigLocal{Image: &model.ImagePricingLocal{PricePerImageUsd: 0.04}},
			body:   `{"model":"alias","prompt":"a cat","size":"1024x1024"}`, response: `{"created":1,"data":[{"url":"https://example.test/a.png"}]}`},
		{name: "speech", path: "/v1/audio/speech", model: "speech-next", exempt: "tts-1", contentType: "audio/mpeg", response: "sound",
			config: &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: 15}},
			body:   `{"model":"alias","voice":"alloy","input":"` + strings.Repeat("word ", 400) + `"}`},
		{name: "transcription", path: "/v1/audio/transcriptions", model: "gpt-transcribe", exempt: "whisper-1", form: true, contentType: asJSON, response: `{"text":"Hello world"}`},
		{name: "video", path: "/v1/videos", model: "video-next", exempt: "sora-2", config: perSecond, contentType: asJSON,
			body:     `{"model":"alias","prompt":"a cat","seconds":"4","size":"1280x720"}`,
			response: `{"id":"video_1","object":"video","status":"queued","model":"m","seconds":"4","size":"1280x720"}`},
	}
}

// chargeOn relays the endpoint's request on one host of the provider. Parameters: t is the
// test, modelName the mapped model and host the channel's host. Returns: the quota
// held before the provider call and the settled charge.
func (e regionalEndpoint) chargeOn(t *testing.T, modelName, host string) (held, charged float64) {
	t.Helper()
	const balance = int64(500_000_000)
	xaiVideoSetup(t, balance, false)
	loopbackProvider(t, e.contentType, e.response)
	body, contentType := e.body, "application/json"
	if e.form {
		raw, formType := silentAudioForm(t, 60)
		body, contentType = string(raw), formType
	}
	channel := e.channel
	if channel == 0 {
		channel = channeltype.OpenAI
	}
	c, _, requestID := protocolContext(t, channel, modelName, e.path, body, "https://"+host, balance, 1, false, e.config)
	c.Request.Header.Set("Content-Type", contentType)
	c.Set(ctxkey.ContentType, contentType)
	clearNativeSettledLedger(t, requestID)
	require.Nil(t, e.relay(c))
	drainCriticalTasks(t)
	charged = float64(balance - reloadUserQuota(t))
	require.EqualValues(t, charged, consumeLogQuota(t, requestID), "the consume log states the charge")
	return float64(c.GetInt64(ctxkey.PreConsumedQuotaAmount)), charged
}

// TestRegionalHostSurchargesEveryEndpoint relays every metered endpoint on
// OpenAI's global host and on a data-residency host. The regional request must
// reserve and settle 10% more, once, whatever unit the endpoint is priced in; a
// model released before 2026-03-05 costs the same on both.
func TestRegionalHostSurchargesEveryEndpoint(t *testing.T) {
	for _, endpoint := range regionalEndpoints() {
		t.Run(endpoint.name, func(t *testing.T) {
			held, charged := endpoint.chargeOn(t, endpoint.model, "api.openai.com")
			require.Greater(t, charged, 100.0, "the standard charge must be large enough to show 10%%")
			regionalHeld, regionalCharged := endpoint.chargeOn(t, endpoint.model, "eu.api.openai.com")
			require.InDelta(t, charged*1.1, regionalCharged, 3, "settlement")
			require.InDelta(t, held*1.1, regionalHeld, 3, "reservation")
			if endpoint.exempt == "" {
				return
			}
			held, charged = endpoint.chargeOn(t, endpoint.exempt, "api.openai.com")
			regionalHeld, regionalCharged = endpoint.chargeOn(t, endpoint.exempt, "eu.api.openai.com")
			require.Equal(t, fmt.Sprint(held, charged), fmt.Sprint(regionalHeld, regionalCharged), "%s pays no surcharge", endpoint.exempt)
		})
	}
}
