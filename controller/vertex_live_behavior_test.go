package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// vertexLiveFixtureMeta supplies operator-owned configuration without accessing
// any Google account. Parameters: name is the configured model. Returns: metadata.
func vertexLiveFixtureMeta(name string) *meta.Meta {
	m := &meta.Meta{ChannelType: channeltype.VertextAI, Mode: relaymode.Realtime,
		ActualModelName: name, OriginModelName: "my-live-alias", ChannelId: 984211}
	m.Config.VertexAIProjectID = "operator-project"
	m.Config.Region = "europe-west4"
	m.Config.VertexAIADC = `{"type":"service_account","client_email":"fixture@example.invalid"}`
	return m
}

// vertexLegacyLiveModelIDs names existing operator-configurable IDs omitted from qualified suggestions.
// Parameters: none. Returns: a fresh test fixture slice.
func vertexLegacyLiveModelIDs() []string {
	return []string{"gemini-3.8-live-extended-thinking", "gemini-3.1-flash-live-preview",
		"gemini-3.5-live-translate-preview", "gemini-3.5-transcribe-live"}
}

// TestVertexLiveQualifiedModelSuggestions distinguishes current suggestions from legacy configurability.
// Parameters: t owns assertions. Returns: none; no credentials or entitlement probes occur.
func TestVertexLiveQualifiedModelSuggestions(t *testing.T) {
	t.Parallel()
	models := (&vertexai.Adaptor{}).GetModelList()
	for _, name := range []string{"gemini-3.8-live", "gemini-3.8-flash"} {
		require.Contains(t, models, name)
	}
	// Retiring on 2026-12-13: routable and priced, no longer suggested.
	require.NotContains(t, models, "gemini-live-2.5-flash-native-audio")
	for _, name := range vertexLegacyLiveModelIDs() {
		require.NotContains(t, models, name)
	}
}

// TestVertexLiveEndpointMetadata advertises the implemented transport through
// the same handler used by channel configuration. Parameters: t owns the test. Returns: none.
func TestVertexLiveEndpointMetadata(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/channel/metadata?type=%d", channeltype.VertextAI), nil)
	GetChannelMetadata(c)
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			Endpoints []string `json:"default_endpoints"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success)
	require.Contains(t, body.Data.Endpoints, "realtime")
}

// TestVertexLiveUsesActualRequestMetadata verifies that ordinary metadata
// construction does not replace the configured region with a REST default.
// Parameters: t owns the request fixture. Returns: none; no endpoint is dialed.
func TestVertexLiveUsesActualRequestMetadata(t *testing.T) {
	t.Parallel()
	fixture := vertexLiveFixtureMeta("gemini-3.8-live")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime?model=alias", nil)
	gmw.SetLogger(c, logger.Logger)
	c.Set(ctxkey.Channel, channeltype.VertextAI)
	fixture.Config.Region = "asia-south1"
	c.Set(ctxkey.Config, fixture.Config)
	c.Set(ctxkey.RequestModel, "alias")
	c.Set(ctxkey.ModelMapping, map[string]string{"alias": fixture.ActualModelName})
	m := meta.GetByContext(c)
	require.Equal(t, fixture.ActualModelName, m.ActualModelName)
	endpoint, err := vertexai.LiveRequestURL(m)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("wss://%s-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent", fixture.Config.Region), endpoint)
}

// TestVertexLiveEligibilityDoesNotGuessEntitlements accepts operator-configured
// models without consulting IAM, release stage, or a model allowlist. Parameters:
// t owns the test. Returns: none; the upstream remains the authority on access.
func TestVertexLiveEligibilityDoesNotGuessEntitlements(t *testing.T) {
	t.Parallel()
	for _, name := range append(vertexLegacyLiveModelIDs(), "gemini-3.8-live", "operator-configured-live-id") {
		t.Run(name, func(t *testing.T) {
			m := vertexLiveFixtureMeta(name)
			if name != "operator-configured-live-id" {
				require.NotNil(t, vertexai.GetAdaptor(name), "legacy dispatch remains registered independently of suggestions")
			}
			require.True(t, isGeminiLiveRequest(m))
			require.NoError(t, validateGeminiRealtimeTransport(m))
			require.Equal(t, "vertexai", resolveRealtimePricingAdaptor(m).GetChannelName())
		})
	}
}

// TestVertexLiveNativeDispatchAndReceipt sends one conversation about each model through the
// production route: the caller's alias is bound to the channel's Vertex resource, the input
// arrives unchanged and the receipt is the whole bill. The provider of the environment accepts
// only Vertex's own credential and endpoint.
func TestVertexLiveNativeDispatchAndReceipt(t *testing.T) {
	const input = `{"realtimeInput":{"text":"Hello"}}`
	const receipt = `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AQI="}}]},"turnComplete":true},"usageMetadata":{"promptTokenCount":10,"responseTokenCount":20,"totalTokenCount":30,"promptTokensDetails":[{"modality":"TEXT","tokenCount":10}],"responseTokensDetails":[{"modality":"AUDIO","tokenCount":20}]}}`
	for _, name := range append(vertexLegacyLiveModelIDs(), "gemini-3.8-live", "gemini-live-2.5-flash-native-audio", "operator-configured-live-id") {
		t.Run(name, func(t *testing.T) {
			env := newLiveBudgetEnv(t, liveBudgetOptions{Balance: 1_000_000, Vertex: true, Model: name, Alias: "my-live-alias",
				Script: map[int][]string{1: {receipt}}, Final: 1}, nil)
			conn := env.connect("")
			require.Contains(t, env.setup.Load(), `"model":"projects/operator-project/locations/europe-west4/publishers/google/models/`+name+`"`)
			liveExchange(t, conn, input)
			awaitClose(conn, 5*time.Second)
			row := env.settled()
			require.Equal(t, input, env.received()[0].JSON)
			require.Equal(t, []int{10, 20}, []int{row.PromptTokens, row.CompletionTokens})
			require.Equal(t, true, row.Metadata["realtime_billing_complete"])
			// vertexLivePrices are 1 quota per text input and 20 per audio output token.
			require.Equal(t, 10+20*20, row.Quota)
		})
	}
}
