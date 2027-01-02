package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/stretchr/testify/require"
)

// TestNativeNano3Chat settles native Developer and Vertex image receipts and
// verifies that unsupported controls and insufficient image quota never dispatch.
func TestNativeNano3Chat(t *testing.T) {
	for _, channel := range []int{channeltype.Gemini, channeltype.VertextAI} {
		for _, tc := range []struct {
			name, field string
			balance     int64
			accept      bool
		}{
			{"receipt", "", 2000000, true},
			{"insufficient", "", 30000, false},
			{"unsupported_size", `,"imageConfig":{"imageSize":"8K"}`, 2000000, false},
			{"unsupported_sampling", `,"temperature":0.5`, 2000000, false},
			{"unsupported_extra", `,"extra_body":{"task":"SVG_LAYERING"}`, 2000000, false},
		} {
			t.Run(fmt.Sprintf("%d/%s", channel, tc.name), func(t *testing.T) {
				xaiVideoSetup(t, tc.balance, false)
				type observation struct {
					path    string
					payload map[string]any
					hold    int64
					err     error
				}
				wire := make(chan observation, 1)
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var payload map[string]any
					err := json.NewDecoder(r.Body).Decode(&payload)
					wire <- observation{r.URL.Path, payload, tc.balance - reloadUserQuota(t), err}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"ok"},{"inlineData":{"mimeType":"image/png","data":"YQ=="}}]}}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":1135,"thoughtsTokenCount":7,"totalTokenCount":1242,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120},{"modality":"TEXT","tokenCount":15}]}}`)
				}))
				defer server.Close()
				previous := client.HTTPClient
				client.HTTPClient = server.Client()
				defer func() { client.HTTPClient = previous }()
				body := `{"model":"alias","messages":[{"role":"user","content":"draw"}],"max_tokens":1` + tc.field + `}`
				c, w, _ := protocolContext(t, channel, adaptor.GeminiNanoBanana3Model, "/v1/chat/completions", body, server.URL, tc.balance, 1, false, nil)
				if channel == channeltype.VertextAI {
					c.Set(ctxkey.Config, dbmodel.ChannelConfig{VertexAIProjectID: providerMatrixVertexProject})
					key := fmt.Sprintf("vertexai-token-%d", fallbackChannelID)
					vertexai.Cache.Set(key, providerMatrixVertexToken, time.Minute)
					defer vertexai.Cache.Delete(key)
				}
				apiErr := RelayTextHelper(c)
				drainCriticalTasks(t)
				if !tc.accept {
					require.NotNil(t, apiErr)
					require.Empty(t, wire)
					require.Equal(t, tc.balance, reloadUserQuota(t))
					return
				}
				require.Nil(t, apiErr)
				require.Contains(t, w.Body.String(), "YQ==")
				require.Len(t, wire, 1)
				got := <-wire
				require.NoError(t, got.err)
				require.GreaterOrEqual(t, got.hold, int64(59*16800))
				require.Contains(t, got.path, adaptor.GeminiNanoBanana3Model+":generateContent")
				if channel == channeltype.VertextAI {
					require.Contains(t, got.path, "/locations/global/")
				} else {
					require.Contains(t, got.path, "/v1beta/")
				}
				gen := got.payload["generation_config"].(map[string]any)
				require.Equal(t, map[string]any{"imageSize": "1K", "aspectRatio": "1:1"}, gen["imageConfig"])
				require.Equal(t, tc.balance-int64(16958), reloadUserQuota(t))
			})
		}
	}
}

func TestNativeNano3Catalog(t *testing.T) {
	name := adaptor.GeminiNanoBanana3Model
	require.NotContains(t, geminiOpenaiCompatible.ModelRatios, name)
	for _, a := range []adaptor.Adaptor{&gemini.Adaptor{}, &vertexai.Adaptor{}} {
		require.Contains(t, a.GetModelList(), name)
		cfg := a.GetDefaultModelPricing()[name]
		require.EqualValues(t, 65536, cfg.MaxOutputTokens)
		require.EqualValues(t, 131072, cfg.ContextLength)
		require.InDelta(t, .0336, cfg.Image.PricePerImageUsd, 1e-10)
		require.Equal(t, map[string]float64{"1024x1024": 1}, cfg.Image.SizeMultipliers)
	}
}

func TestNativeNano3Transport(t *testing.T) {
	for _, channel := range []int{channeltype.Gemini, channeltype.VertextAI, channeltype.GeminiOpenAICompatible} {
		for _, mode := range []int{relaymode.ChatCompletions, relaymode.Embeddings, relaymode.ImagesGenerations} {
			err := adaptor.ValidateRESTModelTransport(&meta.Meta{ChannelType: channel, ActualModelName: adaptor.GeminiNanoBanana3Model, Mode: mode})
			if channel != channeltype.GeminiOpenAICompatible && mode == relaymode.ChatCompletions {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, adaptor.ErrModelRequiresNativeImageChat)
			}
		}
	}
}
