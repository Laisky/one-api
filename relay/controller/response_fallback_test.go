package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

var (
	responseFallbackDBOnce    sync.Once
	responseFallbackFixtureMu sync.Mutex
)

const (
	fallbackUserID              = 99001
	fallbackTokenID             = 99002
	fallbackChannelID           = 99003
	fallbackCompatibleChannelID = 99004
	fallbackAnthropicChannelID  = 99005
	fallbackOpenAIChannelID     = 99006
	fallbackNVIDIAChannelID     = 99007
)

func TestRenderChatResponseAsResponseAPI(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(ctxkey.RequestId, "req_123")

	textResp := &openai_compatible.SlimTextResponse{
		Choices: []openai_compatible.TextResponseChoice{
			{
				Message:      relaymodel.Message{Role: "assistant", Content: "Hello there"},
				FinishReason: "stop",
			},
		},
		Usage: relaymodel.Usage{PromptTokens: 12, CompletionTokens: 8, TotalTokens: 20},
	}

	parallel := true
	request := &openai.ResponseAPIRequest{ParallelToolCalls: &parallel}
	meta := &metalib.Meta{ActualModelName: "gpt-fallback"}

	err := renderChatResponseAsResponseAPI(c, http.StatusOK, textResp, request, meta)
	require.NoError(t, err, "unexpected error rendering response")

	var resp openai.ResponseAPIResponse
	err = json.Unmarshal(recorder.Body.Bytes(), &resp)
	require.NoError(t, err, "failed to unmarshal response body")

	require.Equal(t, "gpt-fallback", resp.Model, "expected model gpt-fallback")
	require.Equal(t, "completed", resp.Status, "expected status completed")
	require.Len(t, resp.Output, 1, "expected single output item")
	require.Equal(t, "message", resp.Output[0].Type, "expected message output")
	require.NotEmpty(t, resp.Output[0].Content, "expected message content")
	require.Equal(t, "Hello there", resp.Output[0].Content[0].Text, "expected message content preserved")
	require.NotNil(t, resp.Usage, "expected usage to be carried over")
	require.Equal(t, 20, resp.Usage.TotalTokens, "expected total tokens to be 20")
	require.True(t, resp.ParallelToolCalls, "expected parallel tool calls to be true")
}

func TestRelayResponseAPIHelper_FallbackAzure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ensureResponseFallbackFixtures(t)

	prevRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(prevRedis) })

	prevLogConsume := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() { config.SetLogConsumeEnabled(prevLogConsume) })

	upstreamCalled := false
	var upstreamPath string
	var upstreamBody []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		upstreamPath = r.URL.Path
		if r.URL.RawQuery != "" {
			upstreamPath += "?" + r.URL.RawQuery
		}
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err, "failed to read upstream body")
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
		  "id": "chatcmpl-123",
		  "object": "chat.completion",
		  "created": 1741036800,
		  "model": "gpt-4o-mini",
		  "choices": [
		    {
		      "index": 0,
		      "message": {"role": "assistant", "content": "Hi there!"},
		      "finish_reason": "stop"
		    }
		  ],
		  "usage": {"prompt_tokens": 5, "completion_tokens": 8, "total_tokens": 13}
		}`))
	}))
	defer upstream.Close()

	prevClient := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = prevClient })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	requestPayload := `{"model":"gpt-4o-mini","stream":false,"instructions":"You are helpful.","input":[{"role":"user","content":[{"type":"input_text","text":"Hello via response API"}]}],"parallel_tool_calls":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(requestPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer azure-key")
	c.Request = req

	gmw.SetLogger(c, logger.Logger)

	c.Set(ctxkey.Channel, channeltype.Azure)
	c.Set(ctxkey.ChannelId, fallbackChannelID)
	c.Set(ctxkey.TokenId, fallbackTokenID)
	c.Set(ctxkey.TokenName, "fallback-token")
	c.Set(ctxkey.Id, fallbackUserID)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.RequestModel, "gpt-4o-mini")
	c.Set(ctxkey.BaseURL, upstream.URL)
	c.Set(ctxkey.ContentType, "application/json")
	c.Set(ctxkey.RequestId, "req_fallback")
	c.Set(ctxkey.TokenQuotaUnlimited, true)
	c.Set(ctxkey.TokenQuota, int64(0))
	c.Set(ctxkey.Username, "response-fallback")
	c.Set(ctxkey.UserObj, &model.User{Quota: 1_000_000})
	c.Set(ctxkey.ChannelModel, &model.Channel{Id: fallbackChannelID, Type: channeltype.Azure})
	c.Set(ctxkey.Config, model.ChannelConfig{APIVersion: "2024-02-15-preview"})

	apiErr := RelayResponseAPIHelper(c)
	// Drain async billing before assertions/cleanups so its DB writes cannot race
	// this test's fixture teardown under -race (fixes the SQLITE_LOCKED flake).
	drainResponseFallbackBilling(t)
	require.Nil(t, apiErr, "RelayResponseAPIHelper returned error")

	require.Equal(t, http.StatusOK, recorder.Code, "unexpected status code")
	require.True(t, upstreamCalled, "expected upstream to be called")
	require.Contains(t, upstreamPath, "/openai/deployments/gpt-4o-mini/chat/completions", "unexpected upstream path")
	require.Contains(t, upstreamPath, "api-version=", "expected api-version query parameter in upstream path")

	var fallbackResp openai.ResponseAPIResponse
	err := json.Unmarshal(recorder.Body.Bytes(), &fallbackResp)
	require.NoError(t, err, "failed to unmarshal fallback response body")
	require.Equal(t, "completed", fallbackResp.Status, "expected response status completed")
	require.Len(t, fallbackResp.Output, 1, "expected single output item")
	output := fallbackResp.Output[0]
	require.Equal(t, "message", output.Type, "expected message output type")
	require.NotEmpty(t, output.Content, "expected output content")
	require.Equal(t, "Hi there!", output.Content[0].Text, "unexpected output content")
	require.NotNil(t, fallbackResp.Usage, "expected usage")
	require.Equal(t, 13, fallbackResp.Usage.TotalTokens, "unexpected usage total tokens")
	require.Nil(t, fallbackResp.RequiredAction, "did not expect required_action for non-tool response")
	require.True(t, fallbackResp.ParallelToolCalls, "expected parallel tool calls to remain true")

	var chatReq relaymodel.GeneralOpenAIRequest
	err = json.Unmarshal(upstreamBody, &chatReq)
	require.NoError(t, err, "failed to unmarshal upstream chat request")
	require.Equal(t, "gpt-4o-mini", chatReq.Model, "expected chat request model gpt-4o-mini")
	require.Len(t, chatReq.Messages, 2, "expected two messages (system + user)")
	require.Equal(t, "system", chatReq.Messages[0].Role, "expected system role")
	require.Equal(t, "You are helpful.", chatReq.Messages[0].StringContent(), "system message not preserved")
	require.Equal(t, "user", chatReq.Messages[1].Role, "expected user role")
	require.Equal(t, "Hello via response API", chatReq.Messages[1].StringContent(), "user message not preserved")
}

func TestRelayResponseAPIHelper_FallbackSearchPreviewModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ensureResponseFallbackFixtures(t)

	prevRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(prevRedis) })

	prevLogConsume := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() { config.SetLogConsumeEnabled(prevLogConsume) })

	upstreamCalled := false
	var upstreamPath string
	var upstreamBody []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		upstreamPath = r.URL.Path
		if r.URL.RawQuery != "" {
			upstreamPath += "?" + r.URL.RawQuery
		}
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err, "failed to read upstream body")
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
		  "id": "chatcmpl-fallback-search",
		  "object": "chat.completion",
		  "created": 1741036800,
		  "model": "gpt-4o-mini-search-preview",
		  "choices": [
		    {
		      "index": 0,
		      "message": {"role": "assistant", "content": "search fallback ok"},
		      "finish_reason": "stop"
		    }
		  ],
		  "usage": {"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14}
		}`))
	}))
	t.Cleanup(upstream.Close)

	prevClient := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = prevClient })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	requestPayload := `{"model":"gpt-4o-mini-search-preview","stream":false,"instructions":"You are helpful.","input":[{"role":"user","content":[{"type":"input_text","text":"Hello via response API"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(requestPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer openai-key")
	c.Request = req

	gmw.SetLogger(c, logger.Logger)

	c.Set(ctxkey.Channel, channeltype.OpenAI)
	c.Set(ctxkey.ChannelId, fallbackOpenAIChannelID)
	c.Set(ctxkey.ChannelModel, &model.Channel{Id: fallbackOpenAIChannelID, Type: channeltype.OpenAI})
	c.Set(ctxkey.TokenId, fallbackTokenID)
	c.Set(ctxkey.TokenName, "fallback-token")
	c.Set(ctxkey.Id, fallbackUserID)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.RequestModel, "gpt-4o-mini-search-preview")
	c.Set(ctxkey.BaseURL, upstream.URL)
	c.Set(ctxkey.ContentType, "application/json")
	c.Set(ctxkey.RequestId, "req_fallback_search_preview")
	c.Set(ctxkey.TokenQuotaUnlimited, true)
	c.Set(ctxkey.TokenQuota, int64(0))
	c.Set(ctxkey.Username, "response-fallback")
	c.Set(ctxkey.UserObj, &model.User{Quota: 1_000_000})
	c.Set(ctxkey.Config, model.ChannelConfig{})

	apiErr := RelayResponseAPIHelper(c)
	// Drain async billing before assertions/cleanups so its DB writes cannot race
	// this test's fixture teardown under -race (fixes the SQLITE_LOCKED flake).
	drainResponseFallbackBilling(t)
	require.Nil(t, apiErr, "RelayResponseAPIHelper returned error")

	require.Equal(t, http.StatusOK, recorder.Code, "unexpected status code")
	require.True(t, upstreamCalled, "expected upstream to be called")
	require.Equal(t, "/v1/chat/completions", upstreamPath, "expected chat completions fallback for search-preview model")

	var chatReq relaymodel.GeneralOpenAIRequest
	err := json.Unmarshal(upstreamBody, &chatReq)
	require.NoError(t, err, "failed to unmarshal upstream chat request")
	require.Equal(t, "gpt-4o-mini-search-preview", chatReq.Model, "expected chat request model unchanged")
	require.Len(t, chatReq.Messages, 2, "expected system+user messages")
	require.Equal(t, "You are helpful.", chatReq.Messages[0].StringContent())
	require.Equal(t, "Hello via response API", chatReq.Messages[1].StringContent())

	var fallbackResp openai.ResponseAPIResponse
	err = json.Unmarshal(recorder.Body.Bytes(), &fallbackResp)
	require.NoError(t, err, "failed to unmarshal fallback response body")
	require.Equal(t, "completed", fallbackResp.Status, "expected response status completed")
	require.Len(t, fallbackResp.Output, 1, "expected single output item")
	require.Equal(t, "message", fallbackResp.Output[0].Type)
	require.Equal(t, "search fallback ok", fallbackResp.Output[0].Content[0].Text, "unexpected output content")
	require.NotNil(t, fallbackResp.Usage)
	require.Equal(t, 14, fallbackResp.Usage.TotalTokens, "unexpected usage total tokens")
}

func TestRelayResponseAPIHelper_FallbackNVIDIADeepSeekModelFullPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ensureResponseFallbackFixtures(t)

	prevRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(prevRedis) })

	prevLogConsume := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() { config.SetLogConsumeEnabled(prevLogConsume) })

	upstreamCalled := false
	var upstreamPath string
	var upstreamAuth string
	var upstreamBody []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		upstreamPath = r.URL.Path
		upstreamAuth = r.Header.Get("Authorization")
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err, "failed to read upstream body")
		upstreamBody = body

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
		  "id": "chatcmpl-nvidia",
		  "object": "chat.completion",
		  "created": 1741036800,
		  "model": "deepseek-ai/deepseek-v4-flash",
		  "choices": [
		    {
		      "index": 0,
		      "message": {"role": "assistant", "content": "NVIDIA fallback ok"},
		      "finish_reason": "stop"
		    }
		  ],
		  "usage": {"prompt_tokens": 11, "completion_tokens": 5, "total_tokens": 16}
		}`))
	}))
	t.Cleanup(upstream.Close)

	prevClient := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = prevClient })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	requestPayload := `{"model":"deepseek-ai/deepseek-v4-flash","stream":false,"instructions":"Answer briefly.","input":[{"role":"user","content":[{"type":"input_text","text":"Check NVIDIA response fallback"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer nvapi-integration")
	c.Request = req

	gmw.SetLogger(c, logger.Logger)

	c.Set(ctxkey.Channel, channeltype.NVIDIA)
	c.Set(ctxkey.ChannelId, fallbackNVIDIAChannelID)
	c.Set(ctxkey.ChannelModel, &model.Channel{Id: fallbackNVIDIAChannelID, Type: channeltype.NVIDIA})
	c.Set(ctxkey.TokenId, fallbackTokenID)
	c.Set(ctxkey.TokenName, "fallback-token")
	c.Set(ctxkey.Id, fallbackUserID)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.RequestModel, "deepseek-ai/deepseek-v4-flash")
	c.Set(ctxkey.BaseURL, upstream.URL+"/v1")
	c.Set(ctxkey.ContentType, "application/json")
	c.Set(ctxkey.RequestId, "req_fallback_nvidia")
	c.Set(ctxkey.TokenQuotaUnlimited, true)
	c.Set(ctxkey.TokenQuota, int64(0))
	c.Set(ctxkey.Username, "response-fallback")
	c.Set(ctxkey.UserObj, &model.User{Quota: 1_000_000})
	c.Set(ctxkey.Config, model.ChannelConfig{})

	apiErr := RelayResponseAPIHelper(c)
	// Drain async billing before assertions/cleanups so its DB writes cannot race
	// this test's fixture teardown under -race (fixes the SQLITE_LOCKED flake).
	drainResponseFallbackBilling(t)
	require.Nil(t, apiErr, "RelayResponseAPIHelper returned error")

	require.Equal(t, http.StatusOK, recorder.Code, "unexpected status code")
	require.True(t, upstreamCalled, "expected upstream to be called")
	require.Equal(t, "/v1/chat/completions", upstreamPath, "expected NVIDIA chat fallback path")
	require.Equal(t, "Bearer nvapi-integration", upstreamAuth, "expected NVIDIA bearer auth upstream")

	var chatReq relaymodel.GeneralOpenAIRequest
	err := json.Unmarshal(upstreamBody, &chatReq)
	require.NoError(t, err, "failed to unmarshal upstream chat request")
	require.Equal(t, "deepseek-ai/deepseek-v4-flash", chatReq.Model, "expected mapped NVIDIA model")
	require.False(t, chatReq.Stream, "expected non-streaming chat request")
	require.Len(t, chatReq.Messages, 2, "expected system+user messages")
	require.Equal(t, "system", chatReq.Messages[0].Role)
	require.Equal(t, "Answer briefly.", chatReq.Messages[0].StringContent())
	require.Equal(t, "user", chatReq.Messages[1].Role)
	require.Equal(t, "Check NVIDIA response fallback", chatReq.Messages[1].StringContent())

	metaInfo := metalib.GetByContext(c)
	require.Equal(t, apitype.NVIDIA, metaInfo.APIType, "NVIDIA-hosted DeepSeek weights must keep NVIDIA adaptor")
	require.True(t, metaInfo.ResponseAPIFallback, "expected Response API fallback flag")
	pricingAdaptor := resolvePricingAdaptor(metaInfo)
	require.NotNil(t, pricingAdaptor)
	require.Equal(t, "nvidia", pricingAdaptor.GetChannelName())
	require.Equal(t, 0.0, pricingAdaptor.GetModelRatio("deepseek-ai/deepseek-v4-flash"))

	var fallbackResp openai.ResponseAPIResponse
	err = json.Unmarshal(recorder.Body.Bytes(), &fallbackResp)
	require.NoError(t, err, "failed to unmarshal fallback response body")
	require.Equal(t, "completed", fallbackResp.Status, "expected response status completed")
	require.Len(t, fallbackResp.Output, 1, "expected single output item")
	require.Equal(t, "NVIDIA fallback ok", fallbackResp.Output[0].Content[0].Text)
	require.NotNil(t, fallbackResp.Usage)
	require.Equal(t, 16, fallbackResp.Usage.TotalTokens)
}

func TestRelayResponseAPIHelper_FallbackGroqGPTOSSMultimodalValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ensureResponseFallbackFixtures(t)

	prevRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(prevRedis) })

	prevLogConsume := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() { config.SetLogConsumeEnabled(prevLogConsume) })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	requestPayload := `{"model":"openai/gpt-oss-120b","stream":false,"input":[{"role":"user","content":[{"type":"input_text","text":"describe image"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer groq-key")
	c.Request = req

	gmw.SetLogger(c, logger.Logger)

	c.Set(ctxkey.Channel, channeltype.Groq)
	c.Set(ctxkey.ChannelId, fallbackCompatibleChannelID)
	c.Set(ctxkey.ChannelModel, &model.Channel{Id: fallbackCompatibleChannelID, Type: channeltype.Groq})
	c.Set(ctxkey.TokenId, fallbackTokenID)
	c.Set(ctxkey.TokenName, "fallback-token")
	c.Set(ctxkey.Id, fallbackUserID)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.RequestModel, "openai/gpt-oss-120b")
	c.Set(ctxkey.BaseURL, "https://api.groq.com/openai")
	c.Set(ctxkey.ContentType, "application/json")
	c.Set(ctxkey.RequestId, "req_fallback_groq_validation")
	c.Set(ctxkey.TokenQuotaUnlimited, true)
	c.Set(ctxkey.TokenQuota, int64(0))
	c.Set(ctxkey.Username, "response-fallback")
	c.Set(ctxkey.UserObj, &model.User{Quota: 1_000_000})
	c.Set(ctxkey.Config, model.ChannelConfig{})

	apiErr := RelayResponseAPIHelper(c)
	// Drain async billing before assertions/cleanups so its DB writes cannot race
	// this test's fixture teardown under -race (fixes the SQLITE_LOCKED flake).
	drainResponseFallbackBilling(t)
	require.NotNil(t, apiErr, "expected validation error for multimodal gpt-oss request")
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	require.Equal(t, "invalid_request_error", apiErr.Code)
	require.Contains(t, apiErr.Message, "openai/gpt-oss-120b")
	require.Contains(t, apiErr.Message, "only supports text content")
}

func TestRelayResponseAPIHelper_FallbackBlocksDisallowedWebSearch(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	ensureResponseFallbackFixtures(t)

	prevRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(prevRedis) })

	prevLogConsume := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() { config.SetLogConsumeEnabled(prevLogConsume) })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	requestPayload := `{"model":"gpt-4o-mini","input":[{"role":"user","content":[{"type":"input_text","text":"hello"}]}],"tools":[{"type":"web_search"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer azure-key")
	c.Request = req

	gmw.SetLogger(c, logger.Logger)

	channel := &model.Channel{Id: fallbackChannelID, Type: channeltype.Azure, Name: "azure-fallback", Status: model.ChannelStatusEnabled}
	err := channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"code_interpreter"},
		Pricing: map[string]model.ToolPricingLocal{
			"code_interpreter": {UsdPerCall: 0.03},
		},
	})
	require.NoError(t, err, "failed to set channel tooling")

	c.Set(ctxkey.Channel, channeltype.Azure)
	c.Set(ctxkey.ChannelId, fallbackChannelID)
	c.Set(ctxkey.ChannelModel, channel)
	c.Set(ctxkey.TokenId, fallbackTokenID)
	c.Set(ctxkey.TokenName, "fallback-token")
	c.Set(ctxkey.Id, fallbackUserID)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.RequestModel, "gpt-4o-mini")
	c.Set(ctxkey.BaseURL, "https://example.azure.com")
	c.Set(ctxkey.ContentType, "application/json")
	c.Set(ctxkey.TokenQuotaUnlimited, true)
	c.Set(ctxkey.TokenQuota, int64(0))
	c.Set(ctxkey.Username, "response-fallback")
	c.Set(ctxkey.UserObj, &model.User{Quota: 1_000_000})
	c.Set(ctxkey.Config, model.ChannelConfig{})

	apiErr := RelayResponseAPIHelper(c)
	// Drain async billing before assertions/cleanups so its DB writes cannot race
	// this test's fixture teardown under -race (fixes the SQLITE_LOCKED flake).
	drainResponseFallbackBilling(t)
	require.NotNil(t, apiErr, "expected error when web_search tool is not whitelisted")
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode, "expected status 400")
	require.Contains(t, apiErr.Message, "web_search", "expected error mentioning web_search")
}

func TestRelayResponseAPIHelper_FallbackStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ensureResponseFallbackFixtures(t)

	prevRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(prevRedis) })

	prevLogConsume := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() { config.SetLogConsumeEnabled(prevLogConsume) })

	upstreamCalled := false
	var upstreamPath string
	var upstreamBody []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		upstreamPath = r.URL.Path
		if r.URL.RawQuery != "" {
			upstreamPath += "?" + r.URL.RawQuery
		}
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err, "failed to read upstream body")
		upstreamBody = body

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		require.True(t, ok, "response writer does not support flushing")

		chunks := []string{
			`{"id":"chatcmpl-123","object":"chat.completion.chunk","created":1741036800,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-123","object":"chat.completion.chunk","created":1741036800,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":" world!"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-123","object":"chat.completion.chunk","created":1741036800,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`,
		}
		for _, chunk := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", chunk)
			flusher.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	prevClient := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = prevClient })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	requestPayload := `{"model":"gpt-4o-mini","stream":true,"instructions":"You are helpful.","input":[{"role":"user","content":[{"type":"input_text","text":"Hello via response API stream"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer compat-key")
	c.Request = req

	gmw.SetLogger(c, logger.Logger)

	c.Set(ctxkey.Channel, channeltype.OpenAICompatible)
	c.Set(ctxkey.ChannelId, fallbackCompatibleChannelID)
	c.Set(ctxkey.TokenId, fallbackTokenID)
	c.Set(ctxkey.TokenName, "fallback-token")
	c.Set(ctxkey.Id, fallbackUserID)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.RequestModel, "gpt-4o-mini")
	c.Set(ctxkey.BaseURL, upstream.URL)
	c.Set(ctxkey.ContentType, "application/json")
	c.Set(ctxkey.RequestId, "req_fallback_stream")
	c.Set(ctxkey.TokenQuotaUnlimited, true)
	c.Set(ctxkey.TokenQuota, int64(0))
	c.Set(ctxkey.Username, "response-fallback")
	c.Set(ctxkey.UserObj, &model.User{Quota: 1_000_000})
	c.Set(ctxkey.ChannelModel, &model.Channel{Id: fallbackCompatibleChannelID, Type: channeltype.OpenAICompatible})
	c.Set(ctxkey.Config, model.ChannelConfig{})

	apiErr := RelayResponseAPIHelper(c)
	// Drain async billing before assertions/cleanups so its DB writes cannot race
	// this test's fixture teardown under -race (fixes the SQLITE_LOCKED flake).
	drainResponseFallbackBilling(t)
	require.Nil(t, apiErr, "RelayResponseAPIHelper returned error")

	require.Equal(t, http.StatusOK, recorder.Code, "unexpected status code")
	require.True(t, upstreamCalled, "expected upstream to be called")
	require.True(t, strings.Contains(upstreamPath, "/v1/chat/completions") || strings.Contains(upstreamPath, "/chat/completions"), "unexpected upstream path for streaming fallback: %s", upstreamPath)

	var chatReq relaymodel.GeneralOpenAIRequest
	chatErr := json.Unmarshal(upstreamBody, &chatReq)
	require.NoError(t, chatErr, "failed to unmarshal upstream chat request")
	require.True(t, chatReq.Stream, "expected chat request stream flag to be true")
	require.NotEmpty(t, chatReq.Messages, "expected messages in chat request")
	require.NotEmpty(t, chatReq.Messages[0].StringContent(), "expected user message in chat request")

	events := parseSSEEvents(recorder.Body.String())
	t.Logf("raw SSE: %s", recorder.Body.String())
	t.Logf("parsed SSE events: %+v", events)
	require.NotEmpty(t, events, "expected SSE events, got none")

	var (
		seenCreated   bool
		seenCompleted bool
		deltaCount    int
		finalResponse *openai.ResponseAPIResponse
	)

	for idx, ev := range events {
		if idx == len(events)-1 {
			require.True(t, ev.event == "" && strings.TrimSpace(ev.data) == "[DONE]", "expected final SSE chunk to be [DONE], got event=%q data=%q", ev.event, ev.data)
			continue
		}
		switch ev.event {
		case "response.created":
			seenCreated = true
		case "response.output_text.delta":
			deltaCount++
		case "response.completed":
			seenCompleted = true
			var streamEvent openai.ResponseAPIStreamEvent
			err := json.Unmarshal([]byte(ev.data), &streamEvent)
			require.NoError(t, err, "failed to unmarshal response.completed event")
			require.NotNil(t, streamEvent.Response, "expected response payload in response.completed event")
			finalResponse = streamEvent.Response
		}
	}

	require.True(t, seenCreated, "missing response.created event")
	require.GreaterOrEqual(t, deltaCount, 2, "expected at least two delta events")
	require.True(t, seenCompleted, "missing response.completed event")
	require.NotNil(t, finalResponse, "missing final response")
	require.Equal(t, "completed", finalResponse.Status, "expected final status completed")
	require.NotEmpty(t, finalResponse.Output, "expected output in final response")
	require.NotEmpty(t, finalResponse.Output[0].Content, "expected output content in final response")
	require.Equal(t, "Hello world!", finalResponse.Output[0].Content[0].Text, "unexpected final response text")
	require.NotNil(t, finalResponse.Usage)
	require.Equal(t, 5, finalResponse.Usage.InputTokens)
	require.Equal(t, 7, finalResponse.Usage.OutputTokens)
	require.Equal(t, 12, finalResponse.Usage.TotalTokens)
	require.NotNil(t, finalResponse.Usage, "expected usage in final response")
	require.Equal(t, 12, finalResponse.Usage.TotalTokens, "unexpected usage total tokens in final response")
}

func TestRelayResponseAPIHelper_FallbackStreamingToolCalls(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ensureResponseFallbackFixtures(t)

	prevRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(prevRedis) })

	prevLogConsume := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() { config.SetLogConsumeEnabled(prevLogConsume) })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		require.True(t, ok, "response writer does not support flushing")

		chunks := []string{
			`{"id":"chatcmpl-tool","object":"chat.completion.chunk","created":1741036800,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"call_delta","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
			`{"id":"chatcmpl-tool","object":"chat.completion.chunk","created":1741036801,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"arguments":"{\"location\":\"San Francisco, CA\",\"unit\":\"celsius\"}"}}]},"finish_reason":null}]}`,
			`{"id":"chatcmpl-tool","object":"chat.completion.chunk","created":1741036802,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":18,"completion_tokens":9,"total_tokens":27}}`,
		}
		for _, chunk := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", chunk)
			flusher.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	prevClient := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = prevClient })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	requestPayload := `{"model":"gpt-4o-mini","stream":true,"instructions":"You are helpful.","input":[{"role":"user","content":[{"type":"input_text","text":"Please call get_weather for San Francisco, CA."}]}],"tools":[{"type":"function","name":"get_weather","description":"Get the current weather for a location","parameters":{"type":"object","properties":{"location":{"type":"string"},"unit":{"type":"string"}},"required":["location"]}}],"tool_choice":{"type":"tool","name":"get_weather"}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer compat-key")
	c.Request = req

	gmw.SetLogger(c, logger.Logger)

	c.Set(ctxkey.Channel, channeltype.OpenAICompatible)
	c.Set(ctxkey.ChannelId, fallbackCompatibleChannelID)
	c.Set(ctxkey.TokenId, fallbackTokenID)
	c.Set(ctxkey.TokenName, "fallback-token")
	c.Set(ctxkey.Id, fallbackUserID)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.RequestModel, "gpt-4o-mini")
	c.Set(ctxkey.BaseURL, upstream.URL)
	c.Set(ctxkey.ContentType, "application/json")
	c.Set(ctxkey.RequestId, "req_fallback_stream_tool")
	c.Set(ctxkey.TokenQuotaUnlimited, true)
	c.Set(ctxkey.TokenQuota, int64(0))
	c.Set(ctxkey.Username, "response-fallback")
	c.Set(ctxkey.UserObj, &model.User{Quota: 1_000_000})
	c.Set(ctxkey.ChannelModel, &model.Channel{Id: fallbackCompatibleChannelID, Type: channeltype.OpenAICompatible})
	c.Set(ctxkey.Config, model.ChannelConfig{})

	apiErr := RelayResponseAPIHelper(c)
	// Drain async billing before assertions/cleanups so its DB writes cannot race
	// this test's fixture teardown under -race (fixes the SQLITE_LOCKED flake).
	drainResponseFallbackBilling(t)
	require.Nil(t, apiErr, "RelayResponseAPIHelper returned error")

	require.Equal(t, http.StatusOK, recorder.Code, "unexpected status code")

	events := parseSSEEvents(recorder.Body.String())
	require.NotEmpty(t, events, "expected SSE events, got none")

	var (
		seenRequiredAction bool
		finalResponse      *openai.ResponseAPIResponse
	)

	for _, ev := range events {
		switch ev.event {
		case "response.required_action.added", "response.required_action.delta", "response.required_action.done":
			var streamEvent openai.ResponseAPIStreamEvent
			unmarshalErr := json.Unmarshal([]byte(ev.data), &streamEvent)
			require.NoError(t, unmarshalErr, "failed to decode required_action event")
			require.NotNil(t, streamEvent.RequiredAction, "expected required_action in event")
			require.NotNil(t, streamEvent.RequiredAction.SubmitToolOutputs, "expected submit_tool_outputs in required_action")
			require.NotEmpty(t, streamEvent.RequiredAction.SubmitToolOutputs.ToolCalls, "expected tool call in required_action event")
			seenRequiredAction = true
		case "response.completed":
			var streamEvent openai.ResponseAPIStreamEvent
			err := json.Unmarshal([]byte(ev.data), &streamEvent)
			require.NoError(t, err, "failed to decode response.completed event")
			require.NotNil(t, streamEvent.Response, "expected response payload in response.completed event")
			finalResponse = streamEvent.Response
		}
	}

	require.True(t, seenRequiredAction, "expected required_action events in stream, got %v", events)
	require.NotNil(t, finalResponse, "missing final response payload")
	require.NotNil(t, finalResponse.RequiredAction, "expected required_action in final response")
	require.NotNil(t, finalResponse.RequiredAction.SubmitToolOutputs, "expected submit_tool_outputs in required_action")
	toolCalls := finalResponse.RequiredAction.SubmitToolOutputs.ToolCalls
	require.Len(t, toolCalls, 1, "expected single tool call in final response")
	fn := toolCalls[0].Function
	require.NotNil(t, fn, "expected function in tool call")
	require.Equal(t, "get_weather", fn.Name, "unexpected tool call function name")
	require.NotEmpty(t, fn.Arguments, "expected arguments in tool call function")
}

func TestRelayResponseAPIHelper_FallbackAnthropicStreamingHandled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ensureResponseFallbackFixtures(t)

	prevRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() { common.SetRedisEnabled(prevRedis) })

	prevLogConsume := config.IsLogConsumeEnabled()
	config.SetLogConsumeEnabled(false)
	t.Cleanup(func() { config.SetLogConsumeEnabled(prevLogConsume) })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "anthropic-key" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"invalid x-api-key"}}`))
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)

		events := []string{
			`{"type":"message_start","message":{"id":"msg_123","type":"message","role":"assistant","model":"claude-3-5-haiku","usage":{"input_tokens":5,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"id":"cb_1","type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world!"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":5,"output_tokens":7}}`,
			`{"type":"message_stop"}`,
		}

		for _, ev := range events {
			fmt.Fprintf(w, "data: %s\n\n", ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(upstream.Close)

	prevClient := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = prevClient })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	requestPayload := `{"model":"claude-3.5-haiku","stream":true,"instructions":"You are helpful.","input":[{"role":"user","content":[{"type":"input_text","text":"Hello via response API stream"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer anthropic-key")
	c.Request = req

	gmw.SetLogger(c, logger.Logger)

	c.Set(ctxkey.Channel, channeltype.Anthropic)
	c.Set(ctxkey.ChannelId, fallbackAnthropicChannelID)
	c.Set(ctxkey.TokenId, fallbackTokenID)
	c.Set(ctxkey.TokenName, "fallback-token")
	c.Set(ctxkey.Id, fallbackUserID)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.ModelMapping, map[string]string{})
	c.Set(ctxkey.ChannelRatio, 1.0)
	c.Set(ctxkey.RequestModel, "claude-3.5-haiku")
	c.Set(ctxkey.BaseURL, upstream.URL)
	c.Set(ctxkey.ContentType, "application/json")
	c.Set(ctxkey.RequestId, "req_fallback_stream_anthropic")
	c.Set(ctxkey.TokenQuotaUnlimited, true)
	c.Set(ctxkey.TokenQuota, int64(0))
	c.Set(ctxkey.Username, "response-fallback")
	c.Set(ctxkey.UserObj, &model.User{Quota: 1_000_000})
	c.Set(ctxkey.ChannelModel, &model.Channel{Id: fallbackAnthropicChannelID, Type: channeltype.Anthropic})
	c.Set(ctxkey.Config, model.ChannelConfig{})

	apiErr := RelayResponseAPIHelper(c)
	// Drain async billing before assertions/cleanups so its DB writes cannot race
	// this test's fixture teardown under -race (fixes the SQLITE_LOCKED flake).
	drainResponseFallbackBilling(t)
	require.Nil(t, apiErr, "expected anthropic streaming fallback to succeed")

	require.Equal(t, http.StatusOK, recorder.Code, "expected status 200")

	ct := recorder.Header().Get("Content-Type")
	require.Contains(t, ct, "text/event-stream", "expected text/event-stream content type")

	body := recorder.Body.String()
	events := parseSSEEvents(body)
	require.NotEmpty(t, events, "expected SSE events from anthropic stream, got none. body=%q", body)

	var (
		seenCreated   bool
		seenCompleted bool
		finalResponse *openai.ResponseAPIResponse
	)

	for _, ev := range events {
		switch ev.event {
		case "response.created":
			seenCreated = true
		case "response.completed":
			seenCompleted = true
			var streamEvent openai.ResponseAPIStreamEvent
			err := json.Unmarshal([]byte(ev.data), &streamEvent)
			require.NoError(t, err, "failed to decode response.completed event")
			require.NotNil(t, streamEvent.Response, "expected response payload in response.completed event")
			finalResponse = streamEvent.Response
		}
	}

	require.True(t, seenCreated, "missing response.created event from anthropic stream. events=%#v", events)
	require.True(t, seenCompleted, "missing response.completed event from anthropic stream. events=%#v", events)
	require.NotNil(t, finalResponse, "missing final response payload")
	require.Equal(t, "completed", finalResponse.Status, "expected completed status")
	require.NotEmpty(t, finalResponse.Output, "expected final output")
	require.NotEmpty(t, finalResponse.Output[0].Content, "expected final output content")
	require.Equal(t, "Hello world!", finalResponse.Output[0].Content[0].Text, "unexpected final response text")
}

func TestNormalizeResponseAPIRawBody_RemovesUnsupportedParams(t *testing.T) {
	t.Parallel()
	temp := 0.7
	topP := 0.9
	req := &openai.ResponseAPIRequest{Model: "gpt-5-mini", Temperature: &temp, TopP: &topP}

	sanitizeResponseAPIRequest(req, channeltype.OpenAI)
	require.Nil(t, req.Temperature, "expected temperature pointer to be nil after sanitization")
	require.Nil(t, req.TopP, "expected top_p pointer to be nil after sanitization")

	raw := []byte(`{"model":"gpt-5-mini","temperature":0.7,"top_p":0.9}`)
	patched, _, _, err := normalizeResponseAPIRawBody(raw, req, channeltype.OpenAI)
	require.NoError(t, err, "normalizeResponseAPIRawBody failed")
	require.False(t, bytes.Contains(patched, []byte(`"temperature"`)), "temperature should have been removed: %s", patched)
	require.False(t, bytes.Contains(patched, []byte(`"top_p"`)), "top_p should have been removed: %s", patched)
}

func TestNormalizeResponseAPIRawBody_NormalizesAssistantHistoryContentType(t *testing.T) {
	t.Parallel()
	raw := []byte(`{
	  "model": "gpt-4o-mini",
	  "input": [
	    {"role": "user", "content": [{"type": "input_text", "text": "hi"}]},
	    {"role": "assistant", "content": [{"type": "input_text", "text": "hello"}]}
	  ]
	}`)

	req := &openai.ResponseAPIRequest{Model: "gpt-4o-mini"}
	err := json.Unmarshal(raw, req)
	require.NoError(t, err, "failed to unmarshal request")

	patched, stats, changed, err := normalizeResponseAPIRawBody(raw, req, channeltype.OpenAI)
	require.NoError(t, err, "normalizeResponseAPIRawBody failed")
	require.True(t, changed, "expected raw body to be changed")
	require.Equal(t, 1, stats.AssistantInputTextFixed, "expected assistant input_text to be rewritten")

	var out map[string]any
	err = json.Unmarshal(patched, &out)
	require.NoError(t, err, "failed to unmarshal patched payload")

	input, ok := out["input"].([]any)
	require.True(t, ok, "expected input to be an array")
	require.Len(t, input, 2)

	assistant, ok := input[1].(map[string]any)
	require.True(t, ok)
	content, ok := assistant["content"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, content)
	part, ok := content[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "output_text", part["type"], "expected assistant content type to be output_text")
}

type parsedSSE struct {
	event string
	data  string
}

func parseSSEEvents(raw string) []parsedSSE {
	var events []parsedSSE
	remaining := raw
	for len(remaining) > 0 {
		chunkEnd := strings.Index(remaining, "\n\n")
		var chunk string
		if chunkEnd == -1 {
			chunk = remaining
			remaining = ""
		} else {
			chunk = remaining[:chunkEnd]
			remaining = remaining[chunkEnd+2:]
		}
		chunk = strings.Trim(chunk, "\n")
		if chunk == "" {
			continue
		}

		lines := strings.Split(chunk, "\n")
		var ev parsedSSE
		for _, line := range lines {
			line = strings.TrimRight(line, "\r")
			if strings.HasPrefix(line, "event: ") {
				ev.event = strings.TrimSpace(line[len("event: "):])
			} else if strings.HasPrefix(line, "data: ") {
				dataLine := line[len("data: "):]
				if ev.data != "" {
					ev.data += "\n"
				}
				ev.data += dataLine
			}
		}
		if ev.event != "" || ev.data != "" {
			events = append(events, ev)
		}
	}
	return events
}

// drainResponseFallbackBilling waits for the post-response billing/logging tasks
// that RelayResponseAPIHelper spawns via graceful.GoCritical. Those tasks write to
// the shared in-memory SQLite database on their own goroutines; under -race timing
// they overlap the current test's own fixture cleanups (and the next test's setup),
// which raised SQLITE_LOCKED ("database table is locked") and flaked ~1-in-3 -race
// runs. Draining before any DB mutation serializes them out. Best-effort: a drain
// timeout must not fail an otherwise-passing test.
func drainResponseFallbackBilling(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = graceful.Drain(ctx)
}

func ensureResponseFallbackFixtures(t *testing.T) {
	t.Helper()
	responseFallbackFixtureMu.Lock()
	defer responseFallbackFixtureMu.Unlock()

	// Tests in this package spawn post-response billing/logging tasks via graceful.GoCritical.
	// Wait for them here to avoid SQLITE_BUSY errors when fixtures are reset between tests.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	require.NoError(t, graceful.Drain(ctx), "failed to drain critical tasks")

	ensureResponseFallbackDB(t)

	err := model.DB.AutoMigrate(
		&model.User{},
		&model.Token{},
		&model.Channel{}, &model.ChannelGroup{},
		&model.UserRequestCost{},
		&model.QuotaRefund{},
		&model.Log{},
		&model.Trace{},
		&model.MCPServer{},
		&model.MCPTool{},
	)
	require.NoError(t, err, "failed to migrate tables")

	require.NoError(t, model.DB.Where("token_id = ?", fallbackTokenID).Delete(&model.QuotaRefund{}).Error)

	err = model.DB.Where("id = ?", fallbackUserID).Delete(&model.User{}).Error
	require.NoError(t, err, "failed to clean user fixture")
	user := &model.User{Id: fallbackUserID, Username: "response-fallback", Quota: 1_000_000, Status: model.UserStatusEnabled}
	err = model.DB.Create(user).Error
	require.NoError(t, err, "failed to create user fixture")

	err = model.DB.Where("id = ?", fallbackTokenID).Delete(&model.Token{}).Error
	require.NoError(t, err, "failed to clean token fixture")
	token := &model.Token{
		Id:             fallbackTokenID,
		UserId:         fallbackUserID,
		Key:            "fallback-token-key",
		Name:           "fallback-token",
		Status:         model.TokenStatusEnabled,
		UnlimitedQuota: true,
		RemainQuota:    0,
	}
	err = model.DB.Create(token).Error
	require.NoError(t, err, "failed to create token fixture")

	err = model.DB.Where("id = ?", fallbackChannelID).Delete(&model.Channel{}).Error
	require.NoError(t, err, "failed to clean channel fixture")
	channel := &model.Channel{Id: fallbackChannelID, Type: channeltype.Azure, Name: "azure-fallback", Status: model.ChannelStatusEnabled}
	err = model.DB.Create(channel).Error
	require.NoError(t, err, "failed to create channel fixture")

	err = model.DB.Where("id = ?", fallbackCompatibleChannelID).Delete(&model.Channel{}).Error
	require.NoError(t, err, "failed to clean openai-compatible channel fixture")
	compatibleChannel := &model.Channel{Id: fallbackCompatibleChannelID, Type: channeltype.OpenAICompatible, Name: "compatible-fallback", Status: model.ChannelStatusEnabled}
	err = model.DB.Create(compatibleChannel).Error
	require.NoError(t, err, "failed to create openai-compatible channel fixture")

	err = model.DB.Where("id = ?", fallbackAnthropicChannelID).Delete(&model.Channel{}).Error
	require.NoError(t, err, "failed to clean anthropic channel fixture")
	anthropicChannel := &model.Channel{Id: fallbackAnthropicChannelID, Type: channeltype.Anthropic, Name: "anthropic-fallback", Status: model.ChannelStatusEnabled}
	err = model.DB.Create(anthropicChannel).Error
	require.NoError(t, err, "failed to create anthropic channel fixture")

	err = model.DB.Where("id = ?", fallbackOpenAIChannelID).Delete(&model.Channel{}).Error
	require.NoError(t, err, "failed to clean openai channel fixture")
	openaiChannel := &model.Channel{Id: fallbackOpenAIChannelID, Type: channeltype.OpenAI, Name: "openai-fallback", Status: model.ChannelStatusEnabled}
	err = model.DB.Create(openaiChannel).Error
	require.NoError(t, err, "failed to create openai channel fixture")
}

func ensureResponseFallbackDB(t *testing.T) {
	t.Helper()
	responseFallbackDBOnce.Do(func() {
		if model.DB != nil {
			if model.LOG_DB == nil {
				model.LOG_DB = model.DB
			}
			return
		}
		// Pin the pool to a single connection. Shared-cache SQLite raises SQLITE_LOCKED
		// ("database table is locked") immediately when two pooled connections touch the
		// same table, and busy_timeout does not apply to those table locks. The billing
		// and logging tasks these tests spawn via graceful.GoCritical run on their own
		// goroutines, so with the default pool the fixture resets race them and flake.
		// Every test in this package must additionally drain those tasks before mutating
		// fixtures (see drainResponseFallbackBilling) so a leaked goroutine cannot collide
		// with the next test's setup/cleanup under -race timing.
		db, err := gorm.Open(sqlite.Open("file:response_fallback_tests?mode=memory&cache=shared&_busy_timeout=5000"), &gorm.Config{})
		require.NoError(t, err, "failed to open sqlite database")
		sqlDB, err := db.DB()
		require.NoError(t, err, "failed to access sqlite pool")
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		sqlDB.SetConnMaxLifetime(0)
		model.DB = db
		model.LOG_DB = db
	})
}
