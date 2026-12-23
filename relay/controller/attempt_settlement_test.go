package controller

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestSettleAttemptUsesCapturedIdentity verifies that the detached settlement records
// the cost under the user and the request it was scheduled for. gin recycles its
// context as soon as the handler returns, so the settlement is parked while the same
// context gets the values of another request.
func TestSettleAttemptUsesCapturedIdentity(t *testing.T) {
	const owner, next = 990_100, 990_999
	const ownerRequest, nextRequest = "req_settle_captured", "req_settle_recycled"
	c, _ := newBillingTestContext(t)
	c.Set(ctxkey.Id, owner)
	c.Set(ctxkey.RequestId, ownerRequest)
	t.Cleanup(func() {
		require.NoError(t, model.DB.Where("request_id IN ?", []string{ownerRequest, nextRequest}).Delete(&model.UserRequestCost{}).Error)
	})

	release := make(chan struct{})
	settleAttempt(c, &metalib.Meta{ActualModelName: "gpt-4o"}, "gpt-4o", &relaymodel.Usage{}, nil, 0, func(context.Context) int64 {
		<-release
		return 1207
	})
	require.True(t, c.GetBool(ctxkey.BillingReconciled), "the settlement owns the reservation once it is scheduled")
	c.Set(ctxkey.Id, next)
	c.Set(ctxkey.RequestId, nextRequest)
	close(release)
	drainBilling(t)

	recorded, err := model.GetCostByRequestId(ownerRequest)
	require.NoError(t, err)
	require.Equal(t, owner, recorded.UserID)
	require.EqualValues(t, 1207, recorded.Quota)
	var foreign int64
	require.NoError(t, model.DB.Model(&model.UserRequestCost{}).Where("request_id = ?", nextRequest).Count(&foreign).Error)
	require.Zero(t, foreign, "the next request on the recycled context is not charged")
}

// TestSettleAttemptMarksPaidFailures verifies that a failure with a usage is marked as
// settled, which keeps the retry loop from replaying paid work, and that an unmeasured
// failure or a success is not.
func TestSettleAttemptMarksPaidFailures(t *testing.T) {
	failure := &relaymodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway}
	for name, tc := range map[string]struct {
		usage   *relaymodel.Usage
		failure *relaymodel.ErrorWithStatusCode
		settled bool
	}{
		"paid failure":       {usage: &relaymodel.Usage{PromptTokens: 1}, failure: failure, settled: true},
		"unmeasured failure": {failure: failure},
		"success":            {usage: &relaymodel.Usage{PromptTokens: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newBillingTestContext(t)
			settleAttempt(c, &metalib.Meta{}, "gpt-4o", tc.usage, tc.failure, 0, func(context.Context) int64 { return 0 })
			drainBilling(t)
			require.Equal(t, tc.settled, c.GetBool(responseSettlementKey))
		})
	}
}
