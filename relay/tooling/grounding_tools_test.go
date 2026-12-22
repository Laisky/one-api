package tooling

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/realtime"
)

// groundingChannel returns a channel with a tool configuration. Parameters: t is the
// test, kind the channel type and config its tool settings, nil for the defaults.
func groundingChannel(t *testing.T, kind int, config *model.ChannelToolingConfig) *model.Channel {
	t.Helper()
	channel := &model.Channel{Type: kind, Config: "{}", Name: helper.GetTimeString()}
	if config != nil {
		require.NoError(t, channel.SetToolingConfig(config))
	}
	return channel
}

// TestGroundingToolPrices compares the price of one use with the published lists, at
// 500,000 quota per USD.
func TestGroundingToolPrices(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     int
		provider adaptor.Adaptor
		model    string
		// Prices of web search, enterprise search and Maps; -1 is refused.
		search, enterprise, maps int64
	}{
		{"developer_3", channeltype.Gemini, &gemini.Adaptor{}, "gemini-3.8-live", 7_000, -1, 7_000},
		{"developer_2", channeltype.Gemini, &gemini.Adaptor{}, "gemini-2.5-flash-native-audio-preview-12-2025", 17_500, -1, 12_500},
		{"vertex_3", channeltype.VertextAI, &vertexai.Adaptor{}, "gemini-3.8-live", 7_000, 7_000, 7_000},
		{"vertex_2", channeltype.VertextAI, &vertexai.Adaptor{}, "gemini-live-2.5-flash-native-audio", 17_500, 22_500, 12_500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := NewGroundingTools(t.Context(), HostedToolPolicy{Channel: groundingChannel(t, tc.kind, nil), Provider: tc.provider}, tc.model)
			for name, want := range map[string]int64{realtime.HostedWebSearch: tc.search, realtime.HostedEnterpriseSearch: tc.enterprise,
				realtime.HostedMaps: tc.maps, realtime.HostedCodeExecution: 0, realtime.HostedURLContext: 0} {
				price, err := policy.Admit(name)
				if want < 0 {
					require.ErrorIs(t, err, realtime.ErrHostedToolUnpriced, name)
					continue
				}
				require.NoError(t, err, name)
				require.Equal(t, want, price, name)
			}
			_, err := policy.Admit(realtime.HostedRetrieval)
			require.ErrorIs(t, err, realtime.ErrHostedToolForbidden, "data stores of the operator are not public")
		})
	}
}

// TestGroundingToolPolicy applies the operator's whitelist and prices under every name of
// a tool, and logs free tools too.
func TestGroundingToolPolicy(t *testing.T) {
	policy := func(config model.ChannelToolingConfig) *GroundingTools {
		return NewGroundingTools(t.Context(), HostedToolPolicy{Channel: groundingChannel(t, channeltype.VertextAI, &config), Provider: &vertexai.Adaptor{}}, "gemini-3.8-live")
	}
	listed := policy(model.ChannelToolingConfig{Whitelist: []string{"google_search", "retrieval"}})
	price, err := listed.Admit(realtime.HostedWebSearch)
	require.NoError(t, err)
	require.EqualValues(t, 7_000, price)
	price, err = listed.Admit(realtime.HostedRetrieval)
	require.NoError(t, err)
	require.EqualValues(t, 1_250, price, "$2.50 per 1,000 requests")
	for _, name := range []string{realtime.HostedMaps, realtime.HostedEnterpriseSearch, realtime.HostedCodeExecution, realtime.HostedURLContext} {
		_, err = listed.Admit(name)
		require.ErrorIs(t, err, realtime.ErrHostedToolForbidden, name)
	}
	priced := policy(model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{
		"google_search_grounding": {QuotaPerCall: 3}, "code_execution": {QuotaPerCall: 5}, "retrieval": {QuotaPerCall: 9}}})
	uses := realtime.HostedUses{Search: 2, Code: 3, URL: 4, Retrieval: 1}
	require.EqualValues(t, 2*3+3*5+9, priced.Quota(uses))
	summary := priced.Summarize(uses, realtime.HostedUses{Search: 1})
	require.EqualValues(t, 30+3, summary.TotalCost)
	require.Equal(t, map[string]int{"web_search": 3, "code_execution": 3, "url_context": 4, "grounding_with_your_data": 1}, summary.Counts)
	require.Equal(t, map[string]int64{"web_search": 9, "code_execution": 15, "url_context": 0, "grounding_with_your_data": 9}, summary.CostByTool)
	require.Nil(t, priced.Summarize(realtime.HostedUses{}, realtime.HostedUses{}))
}
