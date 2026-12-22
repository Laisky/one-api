package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/realtime"
)

// reviewQuote returns a new session's accounting without durable state, and a function
// that feeds it provider frames and returns what the session would then cost, with its
// time held still. Parameters: t is the test handle.
func reviewQuote(t *testing.T) func(frames ...string) int64 {
	t.Helper()
	ctx, now := context.Background(), time.Now().UTC()
	relayMeta := &meta.Meta{ChannelType: channeltype.OpenAI, APIType: channeltype.ToAPIType(channeltype.OpenAI),
		ActualModelName: liveTestModel, OriginModelName: liveTestModel, StartTime: now}
	admission := &liveAdmission{ctx: ctx, meta: relayMeta, pricing: liveSessionPricing(ctx, relayMeta, nil, 1)}
	engine := buildLiveEngine(ctx, logger.Logger, admission, model.LiveSession{Model: liveTestModel, StartedAtMs: now.UnixMilli()}, realtime.NewOpenAILiveLedger())
	return func(frames ...string) int64 {
		t.Helper()
		for _, frame := range frames {
			_, err := engine.ledger.Observe([]byte(frame))
			require.NoError(t, err)
		}
		quote := engine.quoteLocked(engine.started, 0)
		require.False(t, quote.result.UnpricedUsage, "%v", quote.result.BillingIssues)
		return quote.result.TotalQuota
	}
}

// reviewStarted reports a session that delegates to a small model with a small limit.
const reviewStarted = `{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`

// reviewDelegation starts one backend call.
const reviewDelegation = `{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"a"}}`

// TestReviewLivePendingPriceSurvivesUpdate checks that a running call keeps the price of
// the settings it started with when the session switches to another model.
func TestReviewLivePendingPriceSurvivesUpdate(t *testing.T) {
	quote := reviewQuote(t)
	idle := quote(reviewStarted)
	first := quote(reviewDelegation)
	require.Greater(t, first, idle)
	require.Equal(t, first, quote(`{"type":"session.updated","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-luna","max_output_tokens":16384}}}}`))
}

// TestReviewLiveNoUsageFailureReleasesPending checks that a call which failed without
// usage costs nothing any more.
func TestReviewLiveNoUsageFailureReleasesPending(t *testing.T) {
	quote := reviewQuote(t)
	idle := quote(reviewStarted)
	require.Greater(t, quote(reviewDelegation), idle)
	require.Equal(t, idle, quote(`{"type":"response.event","event":{"type":"response.failed","response":{"id":"a"}}}`))
}
