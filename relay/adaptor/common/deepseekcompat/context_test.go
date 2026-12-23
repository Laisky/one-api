package deepseekcompat

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// TestDeepSeekToolReceiptIdentity checks that only the dedicated channel and the exact
// official host select the DeepSeek receipt contract.
func TestDeepSeekToolReceiptIdentity(t *testing.T) {
	t.Parallel()
	require.False(t, UsesDeepSeekToolReceiptContract(nil))
	for name, tc := range map[string]struct {
		base    string
		channel int
		want    bool
	}{
		"dedicated":               {"https://fixture.invalid", channeltype.DeepSeek, true},
		"official_host":           {"https://api.deepseek.com/anthropic", channeltype.Anthropic, true},
		"lookalike":               {"https://api.deepseek.com.example", channeltype.OpenAI, false},
		"third_party_same_family": {"https://provider.example", channeltype.OpenAI, false},
	} {
		require.Equal(t, tc.want, UsesDeepSeekToolReceiptContract(&meta.Meta{ChannelType: tc.channel, BaseURL: tc.base}), name)
	}
}
