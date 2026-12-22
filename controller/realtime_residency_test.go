package controller

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// realtimeResidencyMeta routes a Realtime session of modelName to host.
func realtimeResidencyMeta(modelName, host string) *meta.Meta {
	return &meta.Meta{ChannelType: channeltype.OpenAI, BaseURL: "https://" + host, ActualModelName: modelName,
		UserId: 1, TokenId: 1, ChannelId: 1, StartTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)}
}

// TestRealtimeRegionalSurcharge proves a Realtime session on a data-residency host
// reserves and settles 10% more for text, audio, cached and session-time work of a
// model that pays the surcharge, and the standard price for an older model.
func TestRealtimeRegionalSurcharge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	settle := func(modelName, host string, usage rmodel.Usage) float64 {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
		m := realtimeResidencyMeta(modelName, host)
		result, _ := prepareRealtimeReceiptSettlement(realtimeSettlementPricing(m, provider, quota.ComputeInput{GroupRatio: 1,
			ModelRatio: pricing.ResolveModelRatioAt(modelName, nil, nil, provider, m.StartTime), Usage: &usage}), 0, nil)
		return float64(result.TotalQuota)
	}
	receipt := func(record realtime.Record) rmodel.Usage {
		ledger := realtime.NewLedger()
		ledger.Records = []realtime.Record{record}
		return rmodel.Usage{Realtime: ledger, PromptTokens: int(record.Tokens.Input), CompletionTokens: int(record.Tokens.Output)}
	}
	audio := realtime.Record{Tokens: realtime.Tokens{Input: 100_000, Text: 40_000, Audio: 60_000, CachedText: 10_000, Output: 50_000, OutputAudio: 50_000}}
	for _, tc := range []struct {
		name, model string
		usage       func() rmodel.Usage
		want        float64
	}{
		{"receipt", "gpt-realtime-2.1", func() rmodel.Usage { return receipt(audio) }, 1.1},
		{"older model", "gpt-realtime-mini", func() rmodel.Usage { return receipt(audio) }, 1},
		{"transcription of an older session", "gpt-realtime", func() rmodel.Usage {
			return receipt(realtime.Record{Model: "gpt-transcribe", Duration: true, Seconds: 600})
		}, 1.1},
		{"older transcription of a new session", "gpt-realtime-2.1", func() rmodel.Usage {
			return receipt(realtime.Record{Model: "whisper-1", Duration: true, Seconds: 600})
		}, 1},
		{"legacy audio usage without receipts", "gpt-realtime-2.1", func() rmodel.Usage {
			return rmodel.Usage{PromptTokens: 100_000, CompletionTokens: 50_000, PromptTokensDetails: &rmodel.UsagePromptTokensDetails{AudioTokens: 60_000},
				CompletionTokensDetails: &rmodel.UsageCompletionTokensDetails{AudioTokens: 50_000}}
		}, 1.1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			standard := settle(tc.model, "api.openai.com", tc.usage())
			require.Positive(t, standard)
			require.InDelta(t, standard*tc.want, settle(tc.model, "eu.api.openai.com", tc.usage()), 2)
		})
	}
	hold := func(modelName, host string) float64 {
		m := realtimeResidencyMeta(modelName, host)
		amount, err := estimateRealtimeSessionReservation(m, pricing.ResolveModelRatioAt(modelName, nil, nil, provider, m.StartTime), 1, nil, provider)
		require.NoError(t, err)
		require.Positive(t, amount)
		return float64(amount)
	}
	require.InDelta(t, hold("gpt-realtime-2.1", "api.openai.com")*1.1, hold("gpt-realtime-2.1", "eu.api.openai.com"), 2)
	require.Equal(t, hold("gpt-realtime-mini", "api.openai.com"), hold("gpt-realtime-mini", "eu.api.openai.com"))
}

// TestGPTLiveRegionalSurcharge proves a GPT-Live session on a data-residency host
// pays 10% more for active, standby and video time, for its delegated Responses and
// Decisions work and for hosted tools, at each model's own surcharge.
func TestGPTLiveRegionalSurcharge(t *testing.T) {
	t.Parallel()
	admission := func(host string) *liveAdmission {
		m := realtimeResidencyMeta("gpt-live-1.1", host)
		return &liveAdmission{ctx: context.Background(), meta: m, pricing: liveSessionPricing(context.Background(), m, nil, 1)}
	}
	global, regional := admission("api.openai.com"), admission("eu.api.openai.com")
	tokens := realtime.Tokens{Input: 100_000, Text: 100_000, Output: 10_000, OutputText: 10_000}
	for _, tc := range []struct {
		name   string
		record realtime.Record
		want   float64
	}{
		{"session time", realtime.Record{Duration: true, Seconds: 600, PausedSeconds: 300}, 1.1},
		{"video time", realtime.Record{Duration: true, Seconds: 600, VideoSeconds: 600}, 1.1},
		{"delegated response", realtime.Record{Model: "gpt-6-sol", Tokens: tokens}, 1.1},
		{"delegated fast response", realtime.Record{Model: "gpt-6-sol", ServiceTier: "priority", Tokens: tokens}, 1.1},
		{"decisions", realtime.Record{Model: realtime.LiveDecisionModel, Tokens: realtime.Tokens{Input: 100_000, Text: 100_000}}, 1.1},
		{"older delegated model", realtime.Record{Model: "gpt-4.1", Tokens: tokens}, 1},
	} {
		standard, _ := priceRealtimeRecord(global.pricing, tc.record, 1)
		require.Greater(t, standard, int64(100), tc.name)
		charged, _ := priceRealtimeRecord(regional.pricing, tc.record, 1)
		require.InDelta(t, float64(standard)*tc.want, float64(charged), 2, tc.name)
	}
	calls := map[string]int64{"web_search": 3, "code_interpreter": 1}
	standard, priced := global.priceTools("gpt-6-sol", calls)
	require.True(t, priced)
	charged, priced := regional.priceTools("gpt-6-sol", calls)
	require.True(t, priced)
	for name, cost := range standard {
		require.InDelta(t, float64(cost)*1.1, float64(charged[name]), 2, name)
	}
	older, _ := regional.priceTools("gpt-4.1", calls)
	require.Equal(t, standard, older, "a call made by an older model costs the same")
}
