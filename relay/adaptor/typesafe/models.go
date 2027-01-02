package typesafe

import (
	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
)

// modelPricing records TypeSafe's published Jev catalog checked on 2027-01-02.
// Source: https://docs.typesafe.ai/models
// Jev 1.16.0 launched on 2026-12-16 with a 24-month support promise.
// The introductory discount ended 2027-01-01 at 00:00 UTC. Stable still
// targets 1.14.0; preview now targets 1.16.0; aliases change independently.
// $42/B input tokens = $0.042/M input tokens; output tokens are free.
// The official US-only endpoint adds ten percent: 0.0462 USD/M input.
const (
	jevGlobalInputRatio = 0.042 * billingratio.MilliTokensUsd
	jevUSInputRatio     = 0.0462 * billingratio.MilliTokensUsd
)

var modelPricing = func() map[string]adaptor.ModelConfig {
	versions := []struct {
		id, selection string
	}{
		{"jev-1.13.0", "Pinned Jev 1.13 release."},
		{"jev-1.14.0", "Pinned Jev 1.14 release."},
		{"jev-1.16.0", "Pinned Jev 1.16 LTSafe release; support through at least 2028-12-16. Standard price since 2027-01-01 00:00 UTC."},
		{"jev-latest", "Mutable stable alias; documented target: jev-1.14.0."},
		{"jev-preview", "Mutable preview alias; documented target: jev-1.16.0."},
	}
	models := make(map[string]adaptor.ModelConfig, len(versions))
	for _, version := range versions {
		models[version.id] = adaptor.ModelConfig{
			Ratio:            jevGlobalInputRatio,
			CompletionRatio:  0,
			ContextLength:    64000,
			InputModalities:  []string{"text"},
			OutputModalities: []string{"text"},
			Description: "TypeSafe System One typed evaluation (noul/choice/score), not chat. " +
				"64k state+all questions; 32k state+longest question. Input tokens billed; output free. US-only endpoint rate $0.0462/M input (global $0.042/M); operator tariffs remain authoritative. " +
				version.selection,
		}
	}
	return models
}()
