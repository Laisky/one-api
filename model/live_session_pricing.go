package model

import (
	"encoding/json"
	"net/url"

	"github.com/Laisky/errors/v2"
)

// livePricingSnapshot is what a channel contributes to the price of a live session. It
// never holds credentials.
type livePricingSnapshot struct {
	Type int `json:"type"`
	// BaseURL selects a regional surcharge.
	BaseURL      string                `json:"base_url,omitempty"`
	ModelConfigs *string               `json:"model_configs,omitempty"`
	Tooling      *ChannelToolingConfig `json:"tooling,omitempty"`
}

// LivePricingSnapshot returns the prices a session on this channel is admitted at, for
// LiveSession.ChannelPricing: a session may outlive an edit or the deletion of its
// channel, and another instance must still charge what its caller agreed to. Parameters:
// channel is the complete row. Returns: the JSON document or a wrapped error.
func LivePricingSnapshot(channel *Channel) (string, error) {
	snapshot := livePricingSnapshot{Type: channel.Type, ModelConfigs: channel.ModelConfigs, Tooling: channel.GetToolingConfig()}
	if parsed, err := url.Parse(channel.GetBaseURL()); err == nil && parsed.Host != "" {
		// Only the location matters; a URL may carry credentials elsewhere.
		snapshot.BaseURL = (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host}).String()
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return "", errors.Wrap(err, "encode live session prices")
	}
	if len(raw) > MaxLiveSessionLedgerState {
		return "", errors.Errorf("live session prices of %d bytes exceed %d", len(raw), MaxLiveSessionLedgerState)
	}
	return string(raw), nil
}

// PricingChannel returns a channel that carries only the prices this session was admitted
// at, for the pricing functions. It takes no parameters. Returns: nil without an error
// for a session that recorded none.
func (s *LiveSession) PricingChannel() (*Channel, error) {
	if s.ChannelPricing == "" {
		return nil, nil
	}
	var snapshot livePricingSnapshot
	if err := json.Unmarshal([]byte(s.ChannelPricing), &snapshot); err != nil {
		return nil, errors.Wrap(err, "decode live session prices")
	}
	channel := &Channel{Id: s.ChannelID, UUID: s.ChannelUUID, Type: snapshot.Type, BaseURL: &snapshot.BaseURL, ModelConfigs: snapshot.ModelConfigs}
	if err := channel.storeConfig(ChannelConfig{Tooling: snapshot.Tooling}); err != nil {
		return nil, errors.Wrap(err, "restore live session tool prices")
	}
	return channel, nil
}
