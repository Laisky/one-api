package model

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/errkind"
)

const channelTestWebhookSecret = "whsec_Y2hhbm5lbC10ZXN0LXdlYmhvb2stc2VjcmV0"

// TestChannelViewsOmitLiveWebhookSecret checks every text the channel API is built from,
// also for a config whose secret is spelled so that encoding/json still decodes it, is
// repeated, or stands next to malformed members.
func TestChannelViewsOmitLiveWebhookSecret(t *testing.T) {
	for _, tc := range []struct {
		config, visible string
		set             bool
	}{
		{`{"region":"r1","live_webhook_secret":"` + channelTestWebhookSecret + `"}`, `{"region":"r1"}`, true},
		{`{"Live_Webhook_Secret":"` + channelTestWebhookSecret + `"}`, ``, true},
		{`{"live_webhook_secret":"","region":"r1","LIVE_WEBHOOK_SECRET":"` + channelTestWebhookSecret + `"}`, `{"region":"r1"}`, true},
		{`{"endpoint_urls":5,"live_webhook_secret":"` + channelTestWebhookSecret + `"}`, `{"endpoint_urls":5}`, true},
		{`["live_webhook_secret","` + channelTestWebhookSecret + `"]`, ``, false},
		{`{"region":"r1"}`, `{"region":"r1"}`, false},
		{`{"live_webhook_secret":""}`, ``, false},
		{``, ``, false},
	} {
		channel := &Channel{Config: tc.config}
		response := channel.ToResponse()
		require.Equal(t, tc.visible, response.Config, tc.config)
		require.Equal(t, tc.set, response.LiveWebhookSecretSet, tc.config)
		canonical, err := channel.CanonicalConfig()
		if err == nil {
			require.NotContains(t, canonical, channelTestWebhookSecret, tc.config)
		} else {
			require.NotContains(t, err.Error(), channelTestWebhookSecret, tc.config)
		}
	}
}

// TestNormalizeLiveWebhookSecret checks what a submitted config stores: a usable secret is
// kept once under its own name, an empty one is a removal and an unusable one is refused
// without being quoted.
func TestNormalizeLiveWebhookSecret(t *testing.T) {
	for _, tc := range []struct {
		config, stored string
		provided       bool
	}{
		{`{"region":"r1"}`, `{"region":"r1"}`, false},
		{``, ``, false},
		{`{"live_webhook_secret":" ` + channelTestWebhookSecret + ` ","region":"r1"}`, `{"region":"r1","live_webhook_secret":"` + channelTestWebhookSecret + `"}`, true},
		{`{"live_webhook_secret":null,"region":"r1"}`, `{"region":"r1"}`, true},
		{`{"live_webhook_secret":""}`, `{}`, true},
	} {
		channel := &Channel{Config: tc.config}
		require.NoError(t, channel.NormalizeLiveWebhookSecret(), tc.config)
		require.Equal(t, tc.stored, channel.Config, tc.config)
		require.Equal(t, tc.provided, channel.LiveWebhookSecretProvided, tc.config)
	}
	for _, unusable := range []string{`"short-secret"`, `"whsec_not base64 but long enough to pass"`, `5`, `["` + channelTestWebhookSecret + `"]`} {
		channel := &Channel{Config: `{"live_webhook_secret":` + unusable + `}`}
		err := channel.NormalizeLiveWebhookSecret()
		require.Error(t, err, unusable)
		require.Equal(t, errkind.InvalidRequest, errkind.Of(err), unusable)
		for _, private := range []string{"short-secret", "not base64 but", channelTestWebhookSecret} {
			require.NotContains(t, err.Error(), private)
		}
	}
}
