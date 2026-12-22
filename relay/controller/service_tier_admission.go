package controller

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// serviceTierRootKey is the request field that selects a processing tier.
const serviceTierRootKey = "service_tier"

// admitChatServiceTier decides the processing tier of a Chat request before its
// quota is reserved, and records it on meta. Parameters: c supplies the channel's
// prices, meta identifies the attempt and request receives the value to dispatch.
// Returns: a client refusal for a tier OpenAI or Azure does not sell, which includes
// every paid tier on an endpoint without processing tiers.
func admitChatServiceTier(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest) error {
	if meta == nil || request == nil {
		return nil
	}
	if meta.Mode != relaymode.ChatCompletions && meta.Mode != relaymode.ClaudeMessages && openai.RefusesUnpricedServiceTiers(meta.ChannelType) {
		if err := openai.RefuseUnpricedServiceTier(meta, request.ServiceTier); err != nil {
			return errors.Wrap(err, "admit service tier")
		}
		return nil
	}
	tier, err := openai.AdmitServiceTier(c, meta, resolvePricingAdaptor(meta), openai.ShouldForceResponseAPI(meta), request.ServiceTier)
	if err != nil {
		return errors.Wrap(err, "admit service tier")
	}
	request.ServiceTier = tier
	return nil
}

// admitResponseServiceTier decides the processing tier of a native Responses
// request. The provider reads the exact service_tier key of the raw body, so that
// value decides; the typed field also accepts other spellings, which are never
// forwarded. Parameters: c supplies the channel's prices, meta identifies the
// attempt, request receives the admitted tier and rawBody is the client's body.
// Returns: a client refusal for a malformed tier or one OpenAI or Azure does not sell.
func admitResponseServiceTier(c *gin.Context, meta *metalib.Meta, request *openai.ResponseAPIRequest, rawBody []byte) error {
	requested := request.ServiceTier
	var root map[string]json.RawMessage
	if json.Unmarshal(rawBody, &root) == nil && root != nil {
		requested = nil
		if raw, exists := root[serviceTierRootKey]; exists {
			if err := json.Unmarshal(raw, &requested); err != nil {
				return adaptor.UnbillableRequestControl(errors.Wrap(err, "decode service_tier"))
			}
		}
	}
	tier, err := openai.AdmitServiceTier(c, meta, resolvePricingAdaptor(meta), true, requested)
	if err != nil {
		return errors.Wrap(err, "admit service tier")
	}
	request.ServiceTier = tier
	return nil
}

// syncResponseServiceTier makes a raw Responses body state the admitted tier.
// Parameters: root is the decoded body, changed in place, and tier is nil when the
// caller stated none and none is added. Returns: whether root changed, or an
// encoding error.
func syncResponseServiceTier(root map[string]json.RawMessage, tier *string) (bool, error) {
	if tier == nil {
		return false, nil
	}
	encoded, err := json.Marshal(*tier)
	if err != nil {
		return false, errors.Wrap(err, "encode admitted service_tier")
	}
	if bytes.Equal(bytes.TrimSpace(root[serviceTierRootKey]), encoded) {
		return false, nil
	}
	root[serviceTierRootKey] = encoded
	return true, nil
}

// recordStatedServiceTier makes meta name the tier that the final provider request
// states, so a tier an adaptor cannot forward is not charged. Parameters: meta
// identifies the attempt and body is the provider request. OpenAI's own API is told
// exactly the admitted tier and is left alone. It returns nothing.
func recordStatedServiceTier(meta *metalib.Meta, body []byte) {
	if meta == nil || meta.ChannelType == channeltype.OpenAI ||
		(meta.ServiceTier == "" && !bytes.Contains(body, []byte(`"`+serviceTierRootKey+`"`))) {
		return
	}
	meta.ServiceTier = ""
	var root map[string]json.RawMessage
	var stated string
	if json.Unmarshal(body, &root) == nil && json.Unmarshal(root[serviceTierRootKey], &stated) == nil {
		meta.ServiceTier = stated
	}
}

// convertedProcessingUsage is requestedProcessingUsage for the provider request
// this attempt converted. Parameters: c holds the converted request and usage is
// the estimated prompt usage, which is not modified. Returns: the usage quota
// admission prices.
func convertedProcessingUsage(c *gin.Context, usage *relaymodel.Usage) *relaymodel.Usage {
	converted, _ := c.Get(ctxkey.ConvertedRequest)
	return requestedProcessingUsage(converted, usage)
}
