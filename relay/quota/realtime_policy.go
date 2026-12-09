package quota

import (
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// nativeRealtimePricingPolicy separates a provider's receipt protocol from its
// model catalog and published prices. Methods take a configured model ID and
// return policy flags only; they never query account entitlements.
type nativeRealtimePricingPolicy interface {
	UsesGeminiRealtimePricing() bool
	RequiresExplicitRealtimePricing(model string) bool
}

// requiresExplicitRealtimePricing reports whether provider defaults are absent
// or inappropriate for a model. Parameters: provider and name identify pricing.
// Returns: false for providers retaining the existing pricing contract.
func requiresExplicitRealtimePricing(provider adaptor.Adaptor, name string) bool {
	policy, ok := provider.(nativeRealtimePricingPolicy)
	return ok && policy.RequiresExplicitRealtimePricing(name)
}

// usesGeminiRealtimePricing selects the modality resolver by provider protocol.
// Parameters: provider is the selected pricing adaptor. Returns: whether native
// Gemini receipt pricing applies, including to unlisted operator-configured IDs.
func usesGeminiRealtimePricing(provider adaptor.Adaptor) bool {
	policy, ok := provider.(nativeRealtimePricingPolicy)
	return ok && policy.UsesGeminiRealtimePricing()
}

// ValidateRealtimeModelPricing decides whether a native Live session can be
// admitted: before provider work, in the channel editor's readiness check and
// in the model display. Parameters: name, configs, provider and at identify the
// model's effective pricing. Returns: nil when ResolveLiveTariff prices the text
// every session produces and, for a model that answers only in AUDIO, its audio
// output; otherwise an error wrapping ErrRealtimePriceUnavailable. A missing
// optional modality (for example image input) never refuses the session: that
// modality's work is refused before forwarding instead. Providers without the
// native Live pricing contract keep their existing behavior (nil).
func ValidateRealtimeModelPricing(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) error {
	if !usesGeminiRealtimePricing(provider) {
		return nil
	}
	_, err := NewLiveFunding(name, configs, provider, at)
	if err != nil {
		return errors.Wrap(err, "validate native Live pricing")
	}
	return nil
}

// AdmitLiveTariff resolves the tariff a native Live session is admitted and
// funded with. Parameters: as ValidateRealtimeModelPricing. Returns: the tariff
// or ValidateRealtimeModelPricing's refusal.
func AdmitLiveTariff(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (LiveTariff, error) {
	funding, err := NewLiveFunding(name, configs, provider, at)
	if err != nil {
		return LiveTariff{}, errors.Wrap(err, "admit native Live tariff")
	}
	return funding.tariff, nil
}
