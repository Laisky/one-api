package model

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestLivePricingSnapshot checks that a session's price record restores exactly what the
// pricing functions read, and never holds a credential.
func TestLivePricingSnapshot(t *testing.T) {
	base, configs := "https://user:base-secret@eu.api.openai.com:8443/v1?key=query-secret", `{"gpt-6-sol":{"ratio":10,"completion_ratio":5}}`
	channel := &Channel{Id: 7, UUID: "u-7", Type: channeltype.OpenAI, Key: "sk-channel-secret", BaseURL: &base, ModelConfigs: &configs,
		Config: `{"live_webhook_secret":"whsec_hook","sk":"aws-secret","tooling":{"whitelist":["web_search"],"pricing":{"web_search":{"usd_per_call":0.5}}}}`}
	raw, err := LivePricingSnapshot(channel)
	require.NoError(t, err)
	for _, secret := range []string{"base-secret", "query-secret", "sk-channel-secret", "whsec_hook", "aws-secret", "user:"} {
		require.NotContains(t, raw, secret)
	}

	priced, err := (&LiveSession{ChannelID: 7, ChannelUUID: "u-7", ChannelPricing: raw}).PricingChannel()
	require.NoError(t, err)
	require.Equal(t, channeltype.OpenAI, priced.Type)
	require.Equal(t, "https://eu.api.openai.com:8443", priced.GetBaseURL())
	require.Equal(t, channel.GetModelPriceConfigs(), priced.GetModelPriceConfigs())
	require.Equal(t, channel.GetToolingConfig(), priced.GetToolingConfig())
	require.Empty(t, priced.Key)

	none, err := (&LiveSession{}).PricingChannel()
	require.NoError(t, err)
	require.Nil(t, none)
	_, err = (&LiveSession{ChannelPricing: "{"}).PricingChannel()
	require.Error(t, err)
}

// TestToolingSurvivesMalformedSibling checks that a wrong type elsewhere in a channel's
// configuration does not drop its tool whitelist and prices.
func TestToolingSurvivesMalformedSibling(t *testing.T) {
	channel := &Channel{Config: `{"endpoint_urls":5,"tooling":{"whitelist":["web_search"],"pricing":{"web_search":{"usd_per_call":0.5}}}}`}
	tooling := channel.GetToolingConfig()
	require.NotNil(t, tooling)
	require.Equal(t, []string{"web_search"}, tooling.Whitelist)
	require.InDelta(t, 0.5, tooling.Pricing["web_search"].UsdPerCall, 1e-12)
	require.Nil(t, (&Channel{Config: `{`}).GetToolingConfig())
}

// TestLiveSessionVouchedUntil checks who may extend the time a WebSocket session is
// charged for after its instance died: only an owner that observes it.
func TestLiveSessionVouchedUntil(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx, now := context.Background(), time.Now().UTC().UnixMilli()
	session := newLiveSessionFixture(wallet, "live-first", now+1000)
	session.ChannelPricing = `{"type":1}`
	require.NoError(t, ReserveLiveSession(ctx, session))
	read := func() LiveSession {
		row, err := GetLiveSession(ctx, session.ID)
		require.NoError(t, err)
		return *row
	}
	require.Equal(t, now+1000, read().VouchedUntilMs)
	require.NoError(t, ActivateLiveSession(ctx, session.ID, session.LeaseOwner, "sess_vouched", false, now+2000))
	require.Equal(t, now+2000, read().VouchedUntilMs)
	require.NoError(t, CheckpointLiveSession(ctx, session.ID, session.LeaseOwner, LiveSessionCheckpoint{LeaseUntilMs: now + 3000, Vouched: true}))
	require.Equal(t, now+3000, read().VouchedUntilMs)
	require.NoError(t, CheckpointLiveSession(ctx, session.ID, session.LeaseOwner, LiveSessionCheckpoint{LeaseUntilMs: now + 4000}))
	require.Equal(t, now+3000, read().VouchedUntilMs, "an owner that only settles vouches for nothing")

	claimed, err := ClaimExpiredLiveSessions(ctx, "live-next", now+5000, 1000, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, now+3000, claimed[0].VouchedUntilMs)
	require.Equal(t, now+3000, read().VouchedUntilMs)
	require.Equal(t, `{"type":1}`, claimed[0].ChannelPricing)
	require.NoError(t, SettleLiveSession(ctx, session.ID, "live-next", LiveSessionFailed, 0, "", ConsumeLogReconcileDetail{}))
	require.Empty(t, read().ChannelPricing)
}
