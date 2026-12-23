package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// decisionsTestTariff resolves the tariff of modelName on a native OpenAI channel
// with the given operator pricing.
func decisionsTestTariff(t *testing.T, modelName string, configs map[string]model.ModelConfigLocal) (decisionsTariff, error) {
	t.Helper()
	c, m := newOCRPlanContext(t, configs, 1)
	c.Set(ctxkey.Channel, channeltype.OpenAI)
	m.ChannelType, m.APIType = channeltype.OpenAI, channeltype.ToAPIType(channeltype.OpenAI)
	m.BaseURL, m.ActualModelName, m.StartTime = "https://api.openai.com", modelName, time.Now().UTC()
	metalib.Set2Context(c, m)
	return resolveDecisionsTariff(c, m)
}

// TestDecisionsTariffRefusesUnpricedModel verifies that a model without a price is
// a tariff refusal, so nothing is dispatched at a guessed rate. Parameters: t is
// the test handle.
func TestDecisionsTariffRefusesUnpricedModel(t *testing.T) {
	_, err := decisionsTestTariff(t, "gpt-6-without-a-price", nil)
	require.Error(t, err)
	require.True(t, adaptor.IsRequestPricingNotConfigured(err))
	_, err = decisionsTestTariff(t, "gpt-6-luna", nil)
	require.NoError(t, err)
}

// TestDecisionsReservationCoversEveryCacheOutcome verifies the published rates at
// both sides of the long-context boundary: the reservation is the 30-minute write
// price, or the uncached price when the request permits no write. Parameters: t is
// the test handle.
func TestDecisionsReservationCoversEveryCacheOutcome(t *testing.T) {
	tariff, err := decisionsTestTariff(t, "gpt-6-luna", nil)
	require.NoError(t, err)
	require.EqualValues(t, 6_250, tariff.reservation(100_000, true))   // 100,000 x 0.0625.
	require.EqualValues(t, 5_000, tariff.reservation(100_000, false))  // 100,000 x 0.05.
	require.EqualValues(t, 17_000, tariff.reservation(272_000, true))  // 272,000 x 0.0625.
	require.EqualValues(t, 37_500, tariff.reservation(300_000, true))  // 300,000 x 0.125.
	require.EqualValues(t, 30_000, tariff.reservation(300_000, false)) // 300,000 x 0.1.
}

// TestDecisionsReservationCoversCheaperLongContext verifies that an operator tier
// that is cheaper than the base price cannot lower the hold below what a slightly
// shorter input would cost. Parameters: t is the test handle.
func TestDecisionsReservationCoversCheaperLongContext(t *testing.T) {
	tariff, err := decisionsTestTariff(t, "gpt-6-luna", map[string]model.ModelConfigLocal{
		"gpt-6-luna": {Ratio: 1, Tiers: []model.ModelRatioTierLocal{{Ratio: 0.1, InputTokenThreshold: 1_000}}},
	})
	require.NoError(t, err)
	require.EqualValues(t, 999, tariff.reservation(1_010, false), "999 tokens at the base price cost more than 1,010 at the tier price")
}
