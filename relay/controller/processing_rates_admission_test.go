package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// processingRate is one combination of requested tier and provider host with the
// published factor over the standard global price.
type processingRate struct {
	name, model, tier, host string
	factor                  float64
}

// processingRates covers a tariff with context tiers and flat ones. gpt-4.1 was
// released before OpenAI introduced the regional surcharge.
var processingRates = []processingRate{
	{"tiered fast", "gpt-6-sol", "fast", "https://api.openai.com", 2},
	{"tiered flex", "gpt-6-sol", "flex", "https://api.openai.com", 0.5},
	{"tiered auto", "gpt-6-sol", "auto", "https://api.openai.com", 2},
	{"tiered regional", "gpt-6-sol", "", "https://eu.api.openai.com", 1.1},
	{"tiered fast regional", "gpt-6-sol", "fast", "https://eu.api.openai.com", 2.2},
	{"flat fast", "gpt-4.1", "fast", "https://api.openai.com", 1.75},
	{"flat fast on an exempt model", "gpt-4.1", "fast", "https://eu.api.openai.com", 1.75},
	{"flat mini flex", "gpt-5.4-mini", "flex", "https://api.openai.com", 0.5},
	{"flat mini auto", "gpt-5.4-mini", "auto", "https://api.openai.com", 2},
	{"flat mini fast regional", "gpt-5.4-mini", "fast", "https://eu.api.openai.com", 2.2},
}

// TestProcessingRatesReserveWhatTheySettle relays every rate over the Responses and
// Chat APIs with a receipt that uses the whole output allowance. The hold must grow
// with the rate exactly as the charge does, and must cover the charge.
// Parameter t reports failures.
func TestProcessingRatesReserveWhatTheySettle(t *testing.T) {
	const usage = `{"input_tokens":2,"output_tokens":128,"total_tokens":130}`
	for _, protocol := range []string{"responses", "chat"} {
		for _, rate := range processingRates {
			t.Run(protocol+"/"+rate.name, func(t *testing.T) {
				run := func(tier, host string) serviceTierOutcome {
					reported := tier
					if tier == "" || tier == "auto" {
						reported = map[string]string{"": "default", "auto": "priority"}[tier]
					}
					got := runServiceTierRelay(t, serviceTierRelay{protocol: protocol, model: rate.model, extra: serviceTierExtra(tier),
						reported: reported, usage: usage, channel: channeltype.OpenAI, host: host})
					require.Nil(t, got.apiErr)
					require.Positive(t, got.charge)
					require.GreaterOrEqual(t, got.held, got.charge, "the reservation must cover the settled charge")
					return got
				}
				standard, got := run("", "https://api.openai.com"), run(rate.tier, rate.host)
				require.InDelta(t, float64(standard.held)*rate.factor, float64(got.held), 2, "reservation")
				require.InDelta(t, float64(standard.charge)*rate.factor, float64(got.charge), 2, "charge")
			})
		}
	}
}

// TestProcessingRatesFundWebSocketTurns prices the allowance of one WebSocket
// response at every rate. Parameter t reports failures.
func TestProcessingRatesFundWebSocketTurns(t *testing.T) {
	quote := func(modelName, tier, host string) int64 {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		c.Set(ctxkey.ChannelRatio, 1.0)
		c.Set(ctxkey.ChannelModel, &model.Channel{Type: channeltype.OpenAI})
		turns := newResponseWSTurns(c, &metalib.Meta{ChannelType: channeltype.OpenAI, ActualModelName: modelName,
			BaseURL: host, StartTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)}, 0)
		extra := ""
		if tier != "" {
			extra = "," + serviceTierExtra(tier)
		}
		frame := fmt.Sprintf(`{"type":"response.create","model":%q,"input":"hello","max_output_tokens":10000%s}`, modelName, extra)
		added, _, err := turns.quote(context.Background(), []byte(frame), false)
		require.NoError(t, err)
		require.Positive(t, added)
		return added
	}
	for _, rate := range processingRates {
		standard := quote(rate.model, "", "https://api.openai.com")
		require.InDelta(t, float64(standard)*rate.factor, float64(quote(rate.model, rate.tier, rate.host)), 2, rate.name)
	}
}

// TestProcessingRatesFundToolRounds checks that every round of a gateway-run tool
// loop reserves, and provisionally records, the requested tier and the regional
// surcharge. Parameter t reports failures.
func TestProcessingRatesFundToolRounds(t *testing.T) {
	const balance = int64(50_000_000)
	round := func(t *testing.T, modelName, tier, host string) (int64, int64) {
		t.Helper()
		xaiVideoSetup(t, balance, false)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		requestID := fmt.Sprintf("processing-round-%d", time.Now().UnixNano())
		c.Set(ctxkey.Id, fallbackUserID)
		c.Set(ctxkey.RequestId, requestID)
		c.Set(ctxkey.ChannelRatio, 1.0)
		c.Set(ctxkey.TokenQuotaUnlimited, true)
		c.Set(ctxkey.ChannelModel, &model.Channel{Type: channeltype.OpenAI})
		info := &metalib.Meta{UserId: fallbackUserID, TokenId: fallbackTokenID, ChannelType: channeltype.OpenAI, ActualModelName: modelName,
			BaseURL: host, ServiceTier: tier, StartTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)}
		metalib.Set2Context(c, info)
		body := fmt.Appendf(nil, `{"model":%q,"input":"hello","max_output_tokens":10000}`, modelName)
		loop := newMCPToolLoop(c, info, nil, 0)
		loop.usage = &relaymodel.Usage{}
		held, apiErr := loop.fund(mcpRound{body: body, model: modelName, promptTokens: 1000, maxOutput: 10_000, count: 1}, false)
		require.Nil(t, apiErr)
		require.Positive(t, held)

		// A receipt that names no tier is priced at the requested one.
		usage := &relaymodel.Usage{PromptTokens: 1000, CompletionTokens: 10_000, TotalTokens: 11_000}
		input := channelTariff(c, info, modelName)
		input.Usage = usage
		updateMCPRequestCostEstimate(c, input)
		recorded, err := model.GetCostByRequestId(requestID)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, model.DB.Where("request_id = ?", requestID).Delete(&model.UserRequestCost{}).Error)
		})
		return held, recorded.Quota
	}
	for _, rate := range processingRates {
		t.Run(rate.name, func(t *testing.T) {
			standardHold, standardCost := round(t, rate.model, "", "https://api.openai.com")
			hold, cost := round(t, rate.model, rate.tier, rate.host)
			require.InDelta(t, float64(standardHold)*rate.factor, float64(hold), 2, "round reservation")
			require.InDelta(t, float64(standardCost)*rate.factor, float64(cost), 2, "recorded estimate")
			require.GreaterOrEqual(t, hold, cost)
		})
	}
}
