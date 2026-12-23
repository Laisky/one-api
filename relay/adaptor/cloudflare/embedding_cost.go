package cloudflare

import (
	"math"
	"net/http"
	"strconv"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

const (
	// neuronsHeader states what an answer cost, rounded to hundredths of a neuron.
	neuronsHeader = "cf-ai-neurons"
	// neuronQuota is the price of one neuron, USD 0.011 per 1,000, in quota units.
	// Source: https://developers.cloudflare.com/workers-ai/platform/pricing/
	neuronQuota = 0.011 / 1000 * ratio.QuotaPerUsd
	// maxStatedNeurons bounds a plausible header; one embedding request costs far less.
	maxStatedNeurons = 1e9
)

// applyStatedEmbeddingCost replaces an estimated token count of an embedding by the count
// behind the cost that Workers AI states in a header, because its answer has no usage. The
// tokens are priced later, so an operator's own price still applies. Parameters: header is
// the provider's, metaInfo names the model and usage is the count to correct in place; nil
// and a count that the provider reported stay unchanged. It returns nothing.
func applyStatedEmbeddingCost(header http.Header, metaInfo *meta.Meta, usage *model.Usage) {
	if usage == nil || usage.BillingUpperBoundReason != openai.EmbeddingUsageNotReported {
		return
	}
	neurons, err := strconv.ParseFloat(header.Get(neuronsHeader), 64)
	price := ModelRatios[metaInfo.ActualModelName].Ratio
	if err != nil || !(neurons >= 0 && neurons <= maxStatedNeurons) || price <= 0 {
		return // without a usable cost the labelled estimate stands
	}
	// The header can be rounded down by half of its last digit.
	usage.PromptTokens = int(math.Ceil((neurons + 0.005) * neuronQuota / price))
	usage.TotalTokens = usage.PromptTokens
	usage.BillingUpperBoundReason = ""
}
