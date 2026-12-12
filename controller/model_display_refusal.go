package controller

import (
	"time"

	"github.com/Laisky/one-api/model"
	adaptorpkg "github.com/Laisky/one-api/relay/adaptor"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
)

// displayPricingRefusal reports whether request admission refuses a model on
// a channel until the channel's model_configs prices it. It runs the
// admission checks themselves (relaycontroller.EvaluateChannelPricingReadiness):
// an operator-tariff-only model (adaptor.OperatorTariffPolicy) without a
// complete channel tariff, a strict GPT Image model without a reservable
// fallback, or a Live-only model without realtime prices. The gateway never
// serves such a model through the channel, so the display omits it instead
// of quoting a catalog fallback billing never charges. The protocol is
// resolved per model, so an Azure Speech route is judged by its endpoint and
// character tariff. Parameters: channelType and speechEndpoint describe the
// channel (speechEndpoint is its azure_speech_endpoint, usually empty),
// provider is the channel's pricing adaptor, name the client-facing model,
// mapping the channel model mapping, configs its model_configs and at the
// display time.
// Returns: the first unmet PricingRequirement* code and true when admission
// refuses the model, otherwise "" and false.
func displayPricingRefusal(channelType int, speechEndpoint string, provider adaptorpkg.Adaptor, name string, mapping map[string]string, configs map[string]model.ModelConfigLocal, at time.Time) (string, bool) {
	gaps := relaycontroller.EvaluateChannelInstancePricingReadiness(channelType, speechEndpoint, provider, []string{name}, mapping, configs, at)
	if len(gaps) == 0 {
		return "", false
	}
	return gaps[0].Requirement, true
}
