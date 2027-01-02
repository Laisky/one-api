package adaptor_test

import (
	"encoding/json"
	"github.com/gin-gonic/gin"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/ali"
	"github.com/Laisky/one-api/relay/adaptor/alibailian"
	"github.com/Laisky/one-api/relay/adaptor/baiduv2"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/siliconflow"
	"github.com/Laisky/one-api/relay/adaptor/stepfun"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/relaymode"
)

// All checked host schedules below use the published local peak clock and
// China holiday exceptions, not the direct DeepSeek USD tariff.
func TestChineseProviderFlashSchedule(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		models map[string]adaptor.ModelConfig
		ids    []string
	}{
		{"ali", ali.ModelRatios, []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1017", "deepseek-v4.1-flash-1214"}},
		{"alibailian", alibailian.ModelRatios, []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1017", "deepseek-v4.1-flash-1214"}},
		{"baiduv2", baiduv2.ModelRatios, []string{"deepseek-v4.1-flash-1214"}},
		{"stepfun", stepfun.ModelRatios, []string{"deepseek-v4.1-flash"}},
	} {
		for _, id := range tc.ids {
			t.Run(tc.name+"/"+id, func(t *testing.T) {
				cfg, ok := tc.models[id]
				require.True(t, ok)
				require.Equal(t, int32(393_216), cfg.MaxOutputTokens)
				require.Positive(t, cfg.ContextLength)
				for _, at := range []struct {
					wall string
					peak bool
				}{
					{"2027-01-04 08:59", false},
					{"2027-01-04 09:00", true},
					{"2027-01-04 11:59", true},
					{"2027-01-04 12:00", false},
					{"2027-01-04 13:59", false},
					{"2027-01-04 14:00", true},
					{"2027-01-04 17:59", true},
					{"2027-01-04 18:00", false},
					{"2027-01-09 10:00", false},
					{"2027-01-01 10:00", false},
					{"2027-02-12 15:00", false},
					{"2027-02-15 15:00", true},
				} {
					now, err := time.ParseInLocation("2006-01-02 15:04", at.wall, loc)
					require.NoError(t, err)
					got := pricing.ResolveEffectivePricingFromConfig(100, pricing.ApplyTimeWindow(cfg, now))
					input := 1.0
					if at.peak {
						input = 2
					}
					require.InDelta(t, input, got.InputRatio/ratio.MilliTokensRmb, 1e-12, at.wall)
					require.InDelta(t, input*.02, got.CachedInputRatio/ratio.MilliTokensRmb, 1e-12, at.wall)
					require.InDelta(t, input*4, got.OutputRatio/ratio.MilliTokensRmb, 1e-12, at.wall)
				}
			})
		}
	}
}

func TestQianfanFlashSnapshotsKeepDistinctDayparts(t *testing.T) {
	now := time.Date(2027, 1, 2, 2, 0, 0, 0, time.UTC) // Saturday 10:00 in Beijing
	for id, input := range map[string]float64{
		"deepseek-v4.1-flash":      2,
		"deepseek-v4.1-flash-1017": 2,
		"deepseek-v4.1-flash-1214": 1,
		"deepseek-v4-pro-0813":     9,
	} {
		cfg, ok := baiduv2.ModelRatios[id]
		require.True(t, ok, id)
		got := pricing.ResolveEffectivePricingFromConfig(100, pricing.ApplyTimeWindow(cfg, now))
		require.InDelta(t, input, got.InputRatio/ratio.MilliTokensRmb, 1e-12, id)
	}
}

func TestXingWorkspacePublishedListPrice(t *testing.T) {
	cfg, ok := alibailian.ModelRatios["Xing/Xing4.1-Preview"]
	require.True(t, ok)
	require.NotContains(t, ali.ModelRatios, "Xing/Xing4.1-Preview")
	require.Equal(t, int32(1_048_576), cfg.ContextLength)
	require.Equal(t, int32(131_072), cfg.MaxOutputTokens)
	require.InDelta(t, 1.5, cfg.Ratio/ratio.MilliTokensRmb, 1e-12)
	require.InDelta(t, .03, cfg.CachedInputRatio/ratio.MilliTokensRmb, 1e-12)
	require.InDelta(t, 6, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensRmb, 1e-12)
}

func TestSiliconFlowFlashDailyTariff(t *testing.T) {
	cfg, ok := siliconflow.ModelRatios["deepseek-ai/DeepSeek-V4.1-Flash"]
	require.True(t, ok)
	require.NotContains(t, siliconflow.ModelRatios, "deepseek-ai/DeepSeek-V4.1-Flash-1017")
	loc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	for _, tc := range []struct {
		hour, minute int
		input        float64
	}{{1, 59, 2}, {2, 0, 1}, {7, 59, 1}, {8, 0, 2}} {
		now := time.Date(2027, 1, 2, tc.hour, tc.minute, 0, 0, loc)
		got := pricing.ResolveEffectivePricingFromConfig(100, pricing.ApplyTimeWindow(cfg, now))
		require.InDelta(t, tc.input, got.InputRatio/ratio.MilliTokensRmb, 1e-12)
		require.InDelta(t, tc.input*.02, got.CachedInputRatio/ratio.MilliTokensRmb, 1e-12)
		require.InDelta(t, tc.input*4, got.OutputRatio/ratio.MilliTokensRmb, 1e-12)
	}
}

func TestCompatibleFlashRoutesKeepExactModel(t *testing.T) {
	for _, tc := range []struct {
		channel  int
		id, base string
	}{
		{channeltype.StepFun, "deepseek-v4.1-flash", "https://api.stepfun.com"},
		{channeltype.SiliconFlow, "deepseek-ai/DeepSeek-V4.1-Flash", "https://api.siliconflow.cn"},
		{channeltype.AliBailian, "Xing/Xing4.1-Preview", "https://workspace.cn-beijing.maas.aliyuncs.com"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			a := &openai.Adaptor{ChannelType: tc.channel}
			require.Contains(t, a.GetModelList(), tc.id)
			m := &meta.Meta{ChannelType: tc.channel, ActualModelName: tc.id, OriginModelName: tc.id, BaseURL: tc.base, Mode: relaymode.ChatCompletions, RequestURLPath: "/v1/chat/completions"}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			meta.Set2Context(c, m)
			req := &model.GeneralOpenAIRequest{Model: tc.id, MaxTokens: 100, Messages: []model.Message{{Role: "user", Content: "hello"}}}
			converted, err := a.ConvertRequest(c, relaymode.ChatCompletions, req)
			require.NoError(t, err)
			b, err := json.Marshal(converted)
			require.NoError(t, err)
			var got model.GeneralOpenAIRequest
			require.NoError(t, json.Unmarshal(b, &got))
			require.Equal(t, tc.id, got.Model)
			require.Equal(t, req.Messages, got.Messages)
			url, err := a.GetRequestURL(m)
			require.NoError(t, err)
			require.Contains(t, url, tc.base)
			require.Contains(t, url, "/chat/completions")
		})
	}
}
