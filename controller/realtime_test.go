package controller

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// realtimeTestPricing states the prices of a session like liveSessionPricing does for a
// channel. Parameters: m is the route, ratio and group are the model and group ratio,
// configs the channel's prices and provider its pricing adaptor.
func realtimeTestPricing(m *meta.Meta, ratio, group float64, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) quotautil.ComputeInput {
	return quotautil.ComputeInput{ModelName: m.ActualModelName, ModelRatio: ratio, GroupRatio: group, ChannelModelConfigs: configs,
		PricingAdaptor: provider, RequestTime: m.StartTime, ResidencyMultiplier: adaptor.ResidencyMultiplier(provider, m),
		ModelResidency: adaptor.ModelResidency(provider, m)}
}

// TestSettleRealtimeQuotaWithoutReceipts verifies that a session about which nothing is known
// keeps its reservation, which prevents free rides, and that an unidentified payer is never
// charged.
func TestSettleRealtimeQuotaWithoutReceipts(t *testing.T) {
	t.Parallel()
	known := meta.Meta{TokenId: 1, UserId: 1, ChannelId: 1, ActualModelName: "gpt-4o-realtime-preview"}
	for name, tc := range map[string]struct {
		route      meta.Meta
		usage      *rmodel.Usage
		reserved   int64
		want       float64
		reconciled bool
	}{
		"zero usage":                       {known, &rmodel.Usage{}, 100, 100, true},
		"no usage":                         {known, nil, 50, 50, true},
		"zero usage without a reservation": {known, &rmodel.Usage{}, 0, 0, true},
		"incomplete identity":              {meta.Meta{ActualModelName: known.ActualModelName}, &rmodel.Usage{PromptTokens: 100, CompletionTokens: 50}, 0, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/v1/realtime?model=gpt-4o-realtime-preview", nil)
			reservation := realtimeReservation{Reserved: tc.reserved, EstimateFloor: tc.reserved}
			require.Equal(t, tc.want, settleRealtimeQuota(c, &tc.route, tc.usage, reservation, realtimeTestPricing(&tc.route, 1, 1, nil, nil), 0))
			require.Equal(t, tc.reconciled, c.GetBool(ctxkey.BillingReconciled))
		})
	}
}

// TestRtBillingAuditSafetyNet verifies that the safety net survives every state in which a
// session can end.
func TestRtBillingAuditSafetyNet(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]map[string]any{
		"reconciled":     {ctxkey.PreConsumedQuotaAmount: int64(1000), ctxkey.BillingReconciled: true},
		"not reconciled": {ctxkey.PreConsumedQuotaAmount: int64(1000)},
		"no reservation": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
			for key, value := range state {
				c.Set(key, value)
			}
			require.NotPanics(t, func() { rtBillingAuditSafetyNet(c) })
		})
	}
}
