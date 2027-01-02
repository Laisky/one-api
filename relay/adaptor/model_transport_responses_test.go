package adaptor

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGrokBetaNativeTransport verifies the local refusal only applies to the
// native XAI route; third-party bridges and existing models are unaffected.
func TestGrokBetaNativeTransport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		mode              int
		path              string
		base, override    string
		fallback, allowed bool
	}{
		{name: "responses", mode: relaymode.ResponseAPI, path: "/v1/responses", allowed: true},
		{name: "responses query", mode: relaymode.ResponseAPI, path: "/v1/responses?trace=1", allowed: true},
		{name: "chat", mode: relaymode.ChatCompletions, path: "/v1/chat/completions"},
		{name: "messages", mode: relaymode.ClaudeMessages, path: "/v1/messages"},
		{name: "images", mode: relaymode.ImagesGenerations, path: "/v1/images/generations"},
		{name: "wrong path", mode: relaymode.ResponseAPI, path: "/v1/chat/completions"},
		{name: "fallback", mode: relaymode.ResponseAPI, path: "/v1/responses", fallback: true},
		{name: "regional", mode: relaymode.ResponseAPI, path: "/v1/responses", base: "https://us.api.grok.com/v1"},
		{name: "regional override", mode: relaymode.ResponseAPI, path: "/v1/responses", base: "https://api.x.ai", override: "https://us.api.grok.com/v1/responses"},
		{name: "operator proxy", mode: relaymode.ResponseAPI, path: "/v1/responses", base: "https://example.invalid/v1", allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &meta.Meta{Mode: tc.mode, ChannelType: channeltype.XAI, ActualModelName: XAIGrok5BetaModel, OriginModelName: "customer-alias", RequestURLPath: tc.path, BaseURL: tc.base, ResponseAPIFallback: tc.fallback}
			if tc.override != "" {
				m.Config = model.ChannelConfig{EndpointURLs: map[string]string{channeltype.RelayModeToEndpointName(tc.mode): tc.override}}
			}
			err := ValidateRESTModelTransport(m)
			if tc.allowed {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrModelRequiresResponsesTransport)
			require.True(t, IsRESTTransportMismatch(err))
		})
	}
	require.NoError(t, ValidateRESTModelTransport(&meta.Meta{ChannelType: channeltype.OpenAICompatible, ActualModelName: XAIGrok5BetaModel, Mode: relaymode.ChatCompletions}))
	require.NoError(t, ValidateRESTModelTransport(&meta.Meta{ChannelType: channeltype.XAI, ActualModelName: "grok-4.7", Mode: relaymode.ChatCompletions}))
}
