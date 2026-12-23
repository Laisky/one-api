package model

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/stdwebhook"
)

// The signing secret of a channel's GPT-Live webhook is write-only. Admin reads omit it
// and report only whether one is set, and a config submitted without it keeps the stored
// one, so an editor that reads a config and saves it back neither shows nor loses it. An
// explicit empty string or null removes it.

// channelLiveWebhookSecretKey is the config member that holds the secret.
const channelLiveWebhookSecretKey = "live_webhook_secret"

// withoutLiveWebhookSecret drops every member of a channel config that decodes into
// the webhook secret. Parameters: raw is the config text. Returns: the remaining text,
// empty when nothing else is configured, and whether such a member was present.
func withoutLiveWebhookSecret(raw string) (string, bool) {
	members, ok := scanConfigMembers(raw)
	if !ok {
		// Text that is not a JSON object configures nothing; never repeat a secret in it.
		if strings.Contains(strings.ToLower(raw), channelLiveWebhookSecretKey) {
			return "", true
		}
		return raw, false
	}
	secret := channelConfigFieldFor(channelLiveWebhookSecretKey)
	kept := make([]string, 0, len(members))
	for _, member := range members {
		if channelConfigFieldFor(member.key) != secret {
			kept = append(kept, raw[member.start:member.end])
		}
	}
	switch len(kept) {
	case len(members):
		return raw, false
	case 0:
		return "", true
	default:
		return "{" + strings.Join(kept, ",") + "}", true
	}
}

// hasLiveWebhookSecret reports whether the channel stores a webhook secret. It takes no
// parameters.
func (channel *Channel) hasLiveWebhookSecret() bool {
	if _, present := withoutLiveWebhookSecret(channel.Config); !present {
		return false
	}
	// Like LoadConfig's callers, keep what decoded when another member is malformed.
	cfg, _ := decodeChannelConfig(channel.Config)
	return cfg.LiveWebhookSecret != ""
}

// RemoveLiveWebhookSecret drops the secret from the in-memory config, for a copy of the
// channel: the provider signs with one secret per webhook URL and the copy has another
// URL. It takes no parameters.
func (channel *Channel) RemoveLiveWebhookSecret() {
	channel.Config, _ = withoutLiveWebhookSecret(channel.Config)
}

// NormalizeLiveWebhookSecret validates the webhook secret of a submitted config and
// records whether the submission names one, so an update can tell "clear it" from "keep
// it". It takes no parameters. Returns: an invalid-request error, which never quotes the
// secret.
func (channel *Channel) NormalizeLiveWebhookSecret() error {
	rest, present := withoutLiveWebhookSecret(channel.Config)
	if !present {
		return nil
	}
	channel.LiveWebhookSecretProvided = true
	var submitted struct {
		Secret *string `json:"live_webhook_secret"`
	}
	if err := json.Unmarshal([]byte(channel.Config), &submitted); err != nil {
		return errkind.InvalidRequestErr(errors.New("live_webhook_secret must be a string"))
	}
	secret := ""
	if submitted.Secret != nil {
		secret = strings.TrimSpace(*submitted.Secret)
	}
	channel.Config = rest
	if secret == "" {
		if rest == "" {
			// An empty config would mean "keep the stored one".
			channel.Config = "{}"
		}
		return nil
	}
	if _, err := stdwebhook.ParseSecret(secret); err != nil {
		return errkind.InvalidRequestErr(errors.Wrap(err, "invalid live_webhook_secret"))
	}
	return channel.setLiveWebhookSecret(secret)
}

// setLiveWebhookSecret adds the secret to a config that has none. Parameters: secret is
// the value. Returns: an encoding error; text that is not a JSON object is unchanged.
func (channel *Channel) setLiveWebhookSecret(secret string) error {
	config := strings.TrimSpace(channel.Config)
	if config == "" {
		config = "{}"
	}
	members, ok := scanConfigMembers(config)
	if !ok {
		return nil
	}
	encoded, err := json.Marshal(secret)
	if err != nil {
		return errors.Wrap(err, "encode channel webhook secret")
	}
	separator := ","
	if len(members) == 0 {
		separator = ""
	}
	channel.Config = config[:len(config)-1] + separator + `"` + channelLiveWebhookSecretKey + `":` + string(encoded) + "}"
	return nil
}

// resolveLiveWebhookSecret completes a config about to replace a stored one: a
// submission that does not name the secret keeps it. Parameters: stored is the locked
// row's config. Returns: an encoding error.
func (channel *Channel) resolveLiveWebhookSecret(stored string) error {
	if channel.LiveWebhookSecretProvided {
		if channel.Config == "" {
			// Re-encoding the config drops an explicit empty secret, and an empty
			// config is not written at all.
			channel.Config = "{}"
		}
		return nil
	}
	if channel.Config == "" {
		return nil
	}
	if _, present := withoutLiveWebhookSecret(channel.Config); present {
		return nil
	}
	previous, _ := decodeChannelConfig(stored)
	if previous.LiveWebhookSecret == "" {
		return nil
	}
	return channel.setLiveWebhookSecret(previous.LiveWebhookSecret)
}
