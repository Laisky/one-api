package controller

import (
	"context"
	"fmt"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	quota "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func reviewGate(t *testing.T) *gptLiveSpendGate {
	t.Helper()
	g, e := newDetachedGPTLiveSpendGate(context.Background(), logger.Logger, 1, 1, quota.ComputeInput{ModelName: "gpt-live-1.2", GroupRatio: 1, PricingAdaptor: &openai.Adaptor{ChannelType: channeltype.OpenAI}}, false)
	require.NoError(t, e)
	g.reserved = g.initial
	g.Start(time.Now())
	g.reserve = func(_ context.Context, _, delta int64) (int64, error) { return delta, nil }
	return g
}
func reviewFeed(t *testing.T, l *realtime.OpenAILiveLedger, g *gptLiveSpendGate, s string) {
	t.Helper()
	p, e := l.Observe([]byte(s))
	require.NoError(t, e)
	require.NoError(t, g.Observe(p))
}
func TestReviewLiveNoTickAfterFinal(t *testing.T) {
	g := reviewGate(t)
	l := realtime.NewOpenAILiveLedger()
	called := false
	g.reserve = func(_ context.Context, _, _ int64) (int64, error) { called = true; return 0, fmt.Errorf("no balance") }
	reviewFeed(t, l, g, `{"type":"session.closed","usage":{"seconds":1}}`)
	require.NoError(t, g.Tick(time.Now().Add(10*time.Second)))
	require.False(t, called)
}
func TestReviewLivePendingPriceSurvivesUpdate(t *testing.T) {
	g := reviewGate(t)
	l := realtime.NewOpenAILiveLedger()
	g.SetBackend("gpt-6-sol", 512)
	reviewFeed(t, l, g, `{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`)
	reviewFeed(t, l, g, `{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"a"}}`)
	first, e := g.backendEstimateLocked()
	require.NoError(t, e)
	require.Positive(t, first)
	g.SetBackend("gpt-6-luna", 16384)
	reviewFeed(t, l, g, `{"type":"session.updated","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-luna","max_output_tokens":16384}}}}`)
	second, e := g.backendEstimateLocked()
	require.NoError(t, e)
	require.Equal(t, first, second)
}
func TestReviewLiveNoUsageFailureReleasesPending(t *testing.T) {
	g := reviewGate(t)
	l := realtime.NewOpenAILiveLedger()
	g.SetBackend("gpt-6-sol", 512)
	reviewFeed(t, l, g, `{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`)
	reviewFeed(t, l, g, `{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"a"}}`)
	reviewFeed(t, l, g, `{"type":"response.event","event":{"type":"response.failed","response":{"id":"a"}}}`)
	after, e := g.backendEstimateLocked()
	require.NoError(t, e)
	require.Zero(t, after)
}
