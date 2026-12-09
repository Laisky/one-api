package controller

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
)

// TestResponseFallbackGeminiMaxOutputHTTP checks the actual provider body for
// omitted and explicit limits; conversion during estimation must use the same
// output limit as admission.
func TestResponseFallbackGeminiMaxOutputHTTP(t *testing.T) {
	providers := providerMatrixProviders()
	index := slices.IndexFunc(providers, func(p providerMatrixProvider) bool { return p.name == "gemini" })
	require.NotEqual(t, -1, index)
	p := providers[index]
	channelLimit := min(512, max(1, config.DefaultMaxToken/4))
	opts := providerMatrixOptions{prepare: func(c *gin.Context) {
		channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
		require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
			p.actual: {Ratio: 1, CompletionRatio: 2, MaxTokens: int32(channelLimit)},
		}))
	}}
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"omitted", `{"model":"alias","input":"Write a short patch."}`, channelLimit},
		{"explicit", `{"model":"alias","input":"Write a short patch.","max_output_tokens":73}`, 73},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := runProviderMatrix(t, p, false, tc.body, opts)
			requireProviderMatrixDispatched(t, result)
			requireProviderMatrixRoute(t, p, false, result.got)
			var sent struct {
				GenerationConfig struct {
					MaxOutputTokens int `json:"maxOutputTokens"`
				} `json:"generation_config"`
			}
			require.NoError(t, json.Unmarshal(result.got.Body, &sent))
			require.Equal(t, tc.want, sent.GenerationConfig.MaxOutputTokens)
			require.GreaterOrEqual(t, providerMatrixBalance-result.got.User, int64(tc.want)*2)
		})
	}
}
