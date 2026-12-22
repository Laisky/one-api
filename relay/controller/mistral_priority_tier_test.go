package controller

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestMistralPriorityTier proves that Mistral's processing tiers cost what its guide
// says, 1.75 times the list price of every token, in every API format that can ask for
// one. "auto" asks for priority and may get standard processing, and an account can use
// priority by default, so the tier that usage.service_tier names decides. Without one, the
// dearest tier the request allowed is charged as an estimate.
// Source: https://docs.mistral.ai/inference/priority-tier
func TestMistralPriorityTier(t *testing.T) {
	const name = "mistral-medium-latest"
	relay := func(t *testing.T, protocol, tier, reported string, balance int64) serviceTierOutcome {
		t.Helper()
		client, stream := protocol, false
		if len(protocol) > 7 && protocol[len(protocol)-7:] == " stream" {
			client, stream = protocol[:len(protocol)-7], true
		}
		return runServiceTierRelay(t, serviceTierRelay{protocol: client, stream: stream, model: name, extra: serviceTierExtra(tier),
			reported: reported, inUsage: true, channel: channeltype.Mistral, balance: balance})
	}
	// 1,000 input tokens at $1.5 and 100 output tokens at $7.5 per 1M.
	const standard, priority = int64(1_125), int64(1_969)
	for _, tc := range []struct {
		name, tier, reported string
		charge               int64
		estimated            bool
	}{
		{name: "omitted", charge: standard},
		{name: "omitted_reported", reported: "standard", charge: standard},
		{name: "account_default", reported: "priority", charge: priority},
		{name: "priority", tier: "priority", reported: "priority", charge: priority},
		{name: "fast", tier: "fast", reported: "priority", charge: priority},
		{name: "priority_not_reported", tier: "priority", charge: priority, estimated: true},
		{name: "auto_served_as_priority", tier: "auto", reported: "priority", charge: priority},
		{name: "auto_served_as_standard", tier: "auto", reported: "standard", charge: standard},
		{name: "auto_not_reported", tier: "auto", charge: priority, estimated: true},
		{name: "standard_only", tier: "standard_only", reported: "standard", charge: standard},
	} {
		for _, protocol := range []string{"chat", "chat stream", "responses", "responses stream", "messages", "messages stream"} {
			if tc.tier != "" && (protocol == "messages" || protocol == "messages stream") {
				continue // a Claude request names no tier of this provider
			}
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				got := relay(t, protocol, tc.tier, tc.reported, 0)
				require.Nil(t, got.apiErr)
				requireSentTier(t, got, tc.tier)
				require.Equal(t, tc.charge, got.charge)
				require.Equal(t, tc.charge, got.logged)
				require.Equal(t, tc.estimated, got.metadata["billing_estimated"] == true, "metadata %v", got.metadata)
			})
		}
	}
	held := relay(t, "chat", "", "standard", 0).held
	require.Positive(t, held)
	for _, tier := range []string{"priority", "auto"} {
		require.InDelta(t, 1.75*float64(held), float64(relay(t, "chat", tier, "standard", 0).held), 4, tier)
	}
}
