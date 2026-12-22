package quota

import (
	"strings"

	"github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

const (
	// servedModelReason labels a request that cost more because the provider named a
	// dearer model in its answer than the requested one.
	servedModelReason = "served_model_price"
	// modelChoiceReason labels a request that let the provider choose from several
	// models when the answer does not tell which of them did the work.
	modelChoiceReason = "model_choice_upper_bound"
)

// servedTariff is a channel price for the model that a provider named in an answer.
type servedTariff struct {
	name  string // the name the tariff is listed under
	ratio float64
}

// priceAnsweringModels applies the prices of the models that can have done the work.
// A request without a choice of models costs the dearer of the requested model and each
// model the provider named instead. A request with a choice costs what the model named in
// the answer costs, or the dearest choice when the answer names none of them. Parameters:
// requested is the charge at the requested model's price for the same usage. Returns: the
// charge that applies.
func (input ComputeInput) priceAnsweringModels(requested ComputeResult) ComputeResult {
	if input.Usage == nil || input.Usage.Answering == nil || input.Usage.Realtime != nil {
		return requested
	}
	answering := input.Usage.Answering
	// Another model name must not change how the same counters are read.
	usage := *input.Usage
	if usage.PromptCache == relaymodel.PromptCacheUnspecified {
		usage.PromptCache = relaymodel.PromptCacheExcluded
		if input.Usage.PromptIncludesCacheBuckets(input.ModelName) {
			usage.PromptCache = relaymodel.PromptCacheIncluded
		}
	}
	input.Usage = &usage
	if len(answering.Listed) > 0 {
		if chosen, ok := input.priceModelChoice(requested, answering); ok {
			return chosen
		}
	}
	highest := requested
	for _, name := range answering.Served {
		if candidate, applies := input.priceServedModel(name); applies && candidate.TotalQuota > highest.TotalQuota {
			highest = candidate
			highest.ServedModel = name
			highest.UpperBoundReason = joinReasons(candidate.UpperBoundReason, servedModelReason)
		}
	}
	return highest
}

// priceModelChoice prices a request that let the provider choose the model. Parameters:
// requested is the charge at the requested model's price, and answering states the
// choices and the answer. Returns: the charge, and false when the choices do not decide
// it because the provider reported what an unidentified model cost.
func (input ComputeInput) priceModelChoice(requested ComputeResult, answering *relaymodel.AnsweringModels) (ComputeResult, bool) {
	var chosen ComputeResult
	identified := len(answering.Served) > 0
	for _, name := range answering.Served {
		candidate, listed := requested, relaymodel.SameModelName(input.ModelName, name)
		for _, option := range answering.Listed {
			if !listed && relaymodel.SameModelName(option, name) {
				candidate, listed = input.dearestTariff(input.servedTariffs(option))
				candidate.ServedModel = name
			}
		}
		if !listed {
			identified = false
			break
		}
		if chosen.TotalQuota <= candidate.TotalQuota {
			chosen = candidate
		}
	}
	if identified {
		return chosen, true
	}
	if _, reported := reportedCostFloorQuota(input); reported {
		return ComputeResult{}, false
	}
	chosen = requested
	for _, name := range append(append([]string(nil), answering.Listed...), answering.Served...) {
		if candidate, priced := input.dearestTariff(input.servedTariffs(name)); priced && candidate.TotalQuota > chosen.TotalQuota {
			chosen = candidate
			chosen.ServedModel = name
		}
	}
	chosen.UpperBoundReason = joinReasons(chosen.UpperBoundReason, modelChoiceReason)
	return chosen, true
}

// priceServedModel prices the request at the model a provider named in its answer.
// Parameters: name is that model. Returns: the charge, and false when the name does not
// decide the price: it is the requested model, it has no price on this channel, or only
// the requested model has a price that the operator set.
func (input ComputeInput) priceServedModel(name string) (ComputeResult, bool) {
	if relaymodel.SameModelName(input.ModelName, name) {
		return ComputeResult{}, false
	}
	tariffs := input.operatorTariffs(name)
	if len(tariffs) == 0 {
		if input.operatorPrices(input.ModelName) && !adaptor.IsModelRouter(input.PricingAdaptor, input.ModelName) {
			return ComputeResult{}, false
		}
		tariffs = input.answeredTariffs(name)
	}
	return input.dearestTariff(tariffs)
}

// answeredTariffs returns the provider's own prices for a model it named in an answer.
// Parameters: name is that model. Returns: its catalog price or, for a release that the
// catalog does not list, the prices of the other releases of the same model.
func (input ComputeInput) answeredTariffs(name string) []servedTariff {
	if tariffs := input.providerTariffs(name); len(tariffs) > 0 || input.PricingAdaptor == nil {
		return tariffs
	}
	var tariffs []servedTariff
	for listed := range input.PricingAdaptor.GetDefaultModelPricing() {
		if relaymodel.SameModelFamily(listed, name) && !adaptor.RequiresOperatorTariff(input.PricingAdaptor, listed) {
			tariffs = append(tariffs, input.tariffOf(listed))
		}
	}
	return tariffs
}

// dearestTariff prices the request at each of several tariffs. Parameters: tariffs are
// the candidates. Returns: the highest charge, and false when there is no tariff.
func (input ComputeInput) dearestTariff(tariffs []servedTariff) (ComputeResult, bool) {
	var highest ComputeResult
	for index, tariff := range tariffs {
		candidate := input.forReceiptModel(tariff.name)
		candidate.ModelName, candidate.ModelRatio = tariff.name, tariff.ratio
		result, _ := computeWithEmbeddingTariff(candidate)
		if index == 0 || result.TotalQuota > highest.TotalQuota {
			highest = result
		}
	}
	return highest, len(tariffs) > 0
}

// servedTariffs returns the channel's prices of a model: those the operator set, or
// otherwise the provider's own. Another provider's catalog is never used. Parameters:
// name is the provider model name.
func (input ComputeInput) servedTariffs(name string) []servedTariff {
	if tariffs := input.operatorTariffs(name); len(tariffs) > 0 {
		return tariffs
	}
	return input.providerTariffs(name)
}

// operatorTariffs returns the prices that the operator set for a model on this channel.
// Parameters: name is the provider model name. Returns: the entry of exactly this name,
// or every entry that spells the same model differently.
func (input ComputeInput) operatorTariffs(name string) []servedTariff {
	var tariffs []servedTariff
	add := func(listed string) bool {
		if !input.operatorPrices(listed) {
			return false
		}
		tariffs = append(tariffs, input.tariffOf(listed))
		return true
	}
	if add(name) {
		return tariffs
	}
	for listed := range input.ChannelModelConfigs {
		if relaymodel.SameModelName(listed, name) {
			add(listed)
		}
	}
	for listed := range input.ChannelModelRatio {
		if _, configured := input.ChannelModelConfigs[listed]; !configured && relaymodel.SameModelName(listed, name) {
			add(listed)
		}
	}
	return tariffs
}

// operatorPrices reports whether the operator set a token price for a model on this
// channel. Parameters: name is the exact name of the entry.
func (input ComputeInput) operatorPrices(name string) bool {
	if input.ChannelModelRatio[name] > 0 {
		return true
	}
	local, configured := input.ChannelModelConfigs[name]
	return configured && (local.Ratio > 0 || len(local.Tiers) > 0)
}

// providerTariffs returns the prices of a model in the provider's own catalog.
// Parameters: name is the provider model name. Returns: the entry of exactly this name,
// or every entry that spells the same model differently, without models that only an
// operator can price.
func (input ComputeInput) providerTariffs(name string) []servedTariff {
	if input.PricingAdaptor == nil {
		return nil
	}
	catalog := input.PricingAdaptor.GetDefaultModelPricing()
	if _, exact := catalog[name]; exact && !adaptor.RequiresOperatorTariff(input.PricingAdaptor, name) {
		return []servedTariff{input.tariffOf(name)}
	}
	var tariffs []servedTariff
	for listed := range catalog {
		if relaymodel.SameModelName(listed, name) && !adaptor.RequiresOperatorTariff(input.PricingAdaptor, listed) {
			tariffs = append(tariffs, input.tariffOf(listed))
		}
	}
	return tariffs
}

// tariffOf resolves the input price of a listed model. Parameters: listed is the exact
// name of a channel or catalog entry.
func (input ComputeInput) tariffOf(listed string) servedTariff {
	cfg, _ := pricing.ResolveModelConfigRatioOnly(listed, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	ratio := cfg.Ratio
	if input.ChannelModelRatio[listed] > 0 || ratio > 0 {
		ratio = pricing.ResolveModelRatioAt(listed, input.ChannelModelConfigs, input.ChannelModelRatio, input.PricingAdaptor, input.RequestTime)
	}
	return servedTariff{name: listed, ratio: ratio}
}

// HasModelPrice reports whether this channel can price a model by an entry of its own:
// one of the operator or one of the provider's catalog. Parameters: name is the provider
// model name.
func (input ComputeInput) HasModelPrice(name string) bool {
	return len(input.servedTariffs(name)) > 0
}

// ModelPrices returns the entries of this channel that price a model, by the name of the
// entry, with their input ratios. Parameters: name is the provider model name.
func (input ComputeInput) ModelPrices(name string) map[string]float64 {
	entries := map[string]float64{}
	for _, tariff := range input.servedTariffs(name) {
		entries[tariff.name] = tariff.ratio
	}
	return entries
}

// UnpricedServedModels returns the models a provider named in its answer that are not the
// requested one and have no price on this channel, so that the requested model's price
// stands. It is empty when the operator's own price for the requested model decides.
// Parameters: served are the names in the answer.
func (input ComputeInput) UnpricedServedModels(served []string) []string {
	if input.operatorPrices(input.ModelName) && !adaptor.IsModelRouter(input.PricingAdaptor, input.ModelName) {
		return nil
	}
	var unpriced []string
	for _, name := range served {
		if !relaymodel.SameModelName(input.ModelName, name) && !input.HasModelPrice(name) && len(input.answeredTariffs(name)) == 0 {
			unpriced = append(unpriced, name)
		}
	}
	return unpriced
}

// joinReasons adds a label to the reasons of an upper-bound charge. Parameters: existing
// holds the labels so far, separated by semicolons, and added is the new one.
func joinReasons(existing, added string) string {
	return strings.TrimPrefix(existing+";"+added, ";")
}
