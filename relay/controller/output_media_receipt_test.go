package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// generatedImageCase is one answer with a generated image from a fake Gemini provider
// and the charge that the relay must record.
type generatedImageCase struct {
	name, actual string
	group        float64
	local        *dbmodel.ModelConfigLocal
	// usage is the provider's receipt, 1 prompt token and usually 5 output tokens.
	usage string
	want  int64
	// reason is the estimate label of the consume log, empty for an exact charge.
	reason string
}

// generatedImageCases returns the cases shared by the charge and label tests.
func generatedImageCases() []generatedImageCase {
	const plain = `{"promptTokenCount":1,"candidatesTokenCount":5,"totalTokenCount":6}`
	const counted = `{"promptTokenCount":1,"candidatesTokenCount":1120,"totalTokenCount":1121,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]}`
	tokens := &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 4}
	missingTier := &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 4, Image: &dbmodel.ImagePricingLocal{PricePerImageUsd: 0.04, DefaultSize: "2048x2048",
		SizeMultipliers: map[string]float64{"1024x1024": 1, "4096x4096": 3}}}
	return []generatedImageCase{
		{name: "no image price and an uncounted image", actual: "gemini-operator-image", group: 1, local: tokens, usage: plain, want: 1 + 3780*4, reason: "output_image_tokens_not_reported"},
		{name: "no image price and a counted image", actual: "gemini-operator-image", group: 1, local: tokens, usage: counted, want: 1 + 1120*4},
		{name: "rendered size missing in the price table", actual: "gemini-2.5-flash-image", group: 1, local: missingTier, usage: counted, want: 1 + 60000, reason: "output_image_tier_not_in_price_table"},
		{name: "free group", actual: "gemini-operator-image", group: 0, local: tokens, usage: plain, want: 0},
	}
}

// relayGeneratedImage sends one request to a fake provider that answers with an image.
// Parameters: protocol selects the chat, responses or messages relay and stream a
// streamed answer. Returns: the charge of the user ledger and the request ID.
func relayGeneratedImage(t *testing.T, tc generatedImageCase, protocol string, stream bool) (int64, string) {
	t.Helper()
	const balance int64 = 1_000_000
	xaiVideoSetup(t, balance, false)
	oldPre := config.PreConsumedQuota
	config.PreConsumedQuota = 20
	t.Cleanup(func() { config.PreConsumedQuota = oldPre })
	answer := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"YQ=="}}]},"finishReason":"STOP"}],"usageMetadata":` + tc.usage + `}`
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+answer+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	oldClient := client.HTTPClient
	client.HTTPClient = server.Client()
	t.Cleanup(func() { client.HTTPClient = oldClient })

	var path, body string
	var relay func(*gin.Context) *relaymodel.ErrorWithStatusCode
	switch protocol {
	case "chat":
		path, body, relay = "/v1/chat/completions", `{"model":"alias","messages":[{"role":"user","content":"draw"}],"max_tokens":1,"stream":%t}`, RelayTextHelper
	case "responses":
		path, body, relay = "/v1/responses", `{"model":"alias","input":"draw","max_output_tokens":1,"stream":%t}`, RelayResponseAPIHelper
	case "messages":
		path, body, relay = "/v1/messages", `{"model":"alias","messages":[{"role":"user","content":"draw"}],"max_tokens":1,"stream":%t}`, RelayClaudeMessagesHelper
	}
	c, w, requestID := protocolContext(t, channeltype.Gemini, tc.actual, path, fmt.Sprintf(body, stream), server.URL, balance, tc.group, false, tc.local)
	apiErr := relay(c)
	drainCriticalTasks(t)
	require.Nil(t, apiErr)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "YQ==", "the client receives the image")
	charge := balance - reloadUserQuota(t)
	require.Equal(t, charge, consumeLogQuota(t, requestID), "one consume log states the charge")
	return charge, requestID
}

// TestGeneratedImageIsNeverFree verifies through the chat, Responses and Messages relays,
// buffered and streamed, that a generated image without an exact price is charged at the
// dearest one, once, and that counted image tokens and free groups keep their price.
func TestGeneratedImageIsNeverFree(t *testing.T) {
	for _, tc := range generatedImageCases() {
		for _, protocol := range []string{"chat", "responses", "messages"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, protocol, stream), func(t *testing.T) {
					charge, _ := relayGeneratedImage(t, tc, protocol, stream)
					require.Equal(t, tc.want, charge)
				})
			}
		}
	}
}
