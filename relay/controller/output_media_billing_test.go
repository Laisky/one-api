package controller

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

const testImageDataURL = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

// buildTestChannelWithMediaPricing creates a channel with a single model pricing config for tests.
// Parameters: t is the test handle; modelName is the pricing key; cfg is the model pricing config.
// Returns: a channel populated with the provided model pricing configuration.
func buildTestChannelWithMediaPricing(t *testing.T, modelName string, cfg model.ModelConfigLocal) *model.Channel {
	t.Helper()
	channel := &model.Channel{}
	configs := map[string]model.ModelConfigLocal{
		modelName: cfg,
	}
	require.NoError(t, channel.SetModelPriceConfigs(configs))
	return channel
}

// newTestGinContext creates a Gin context suitable for controller billing tests.
// Parameters: t is the test handle.
// Returns: a Gin context with a response recorder attached.
func newTestGinContext(t *testing.T) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	return c
}

// TestResponseAPIMixedMediaPromptAndOutputBilling verifies the prompt tokens of an image
// input and the charge for output images.
func TestResponseAPIMixedMediaPromptAndOutputBilling(t *testing.T) {
	modelName := "media-test-model"
	req := &openai.ResponseAPIRequest{
		Model: modelName,
		Input: openai.ResponseAPIInput{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_text", "text": "describe the image"},
					map[string]any{"type": "input_image", "image_url": testImageDataURL, "detail": "low"},
				},
			},
		},
	}

	ctx := context.Background()
	promptTokens := getResponseAPIPromptTokens(ctx, req)
	textTokens := openai.CountTokenText("describe the image", modelName)
	imageTokens, err := openai.CountImageTokens(testImageDataURL, "low", modelName)
	require.NoError(t, err)
	require.Greater(t, promptTokens, textTokens)
	require.GreaterOrEqual(t, promptTokens, textTokens+imageTokens)

	channel := buildTestChannelWithMediaPricing(t, modelName, model.ModelConfigLocal{
		Image: &model.ImagePricingLocal{
			PricePerImageUsd: 0.02,
			DefaultSize:      "1024x1024",
			DefaultQuality:   "standard",
		},
	})

	c := newTestGinContext(t)
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.OutputImageCount, 2)
	c.Set(ctxkey.ChannelModel, channel)

	meta := &metalib.Meta{
		ActualModelName: modelName,
		ChannelType:     channeltype.OpenAI,
		APIType:         apitype.OpenAI,
		PromptTokens:    promptTokens,
	}
	usage := &relaymodel.Usage{PromptTokens: promptTokens}

	applyOutputImageCharges(c, &usage, meta)

	require.Equal(t, mustImageBaseQuota(t, 0.02, 0, 1.0, 1.0, 2), usage.ToolsCost)
}
