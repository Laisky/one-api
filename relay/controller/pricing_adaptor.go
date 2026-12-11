package controller

import (
	"github.com/Laisky/one-api/relay"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// resolvePricingAdaptor resolves the pricing adaptor for a request.
// Parameters: meta provides APIType and ChannelType identifiers and the
// selected channel instance's config. Returns: the resolved adaptor, or nil if
// neither type maps to a known adaptor. An Azure instance configured with
// azure_service "speech" resolves to the Azure-local Speech catalog, so two
// Azure channels in one process never share each other's tariff policy.
func resolvePricingAdaptor(meta *metalib.Meta) relayadaptor.Adaptor {
	if meta == nil {
		return nil
	}
	if meta.ChannelType == channeltype.Azure {
		// An unknown service keeps the type-level catalog here; dispatch and
		// endpoint selection refuse such a channel before any provider work.
		if service, err := azure.ResolveService(meta.Config.AzureService); err == nil {
			if instance := azure.PricingAdaptorForService(service); instance != nil {
				return instance
			}
		}
	}

	resolved := relay.GetAdaptor(meta.APIType)
	if resolved == nil && meta.ChannelType > channeltype.Unknown && meta.ChannelType < channeltype.Dummy {
		// Channel IDs and API IDs are different namespaces. A channel must
		// pass through the registry mapping before selecting its adaptor.
		resolved = relay.GetAdaptor(channeltype.ToAPIType(meta.ChannelType))
	}

	// The OpenAI adaptor serves every OpenAI-compatible channel, so it must be told
	// which one before it can price the request. Without this the adaptor answers
	// with OpenAI's table and every Doubao/MiniMax/BaiduV2/... model misses,
	// silently falling back to DefaultPricingMethods' 2.5 USD/1M.
	if aware, ok := resolved.(relayadaptor.ChannelTypeAware); ok {
		aware.SetChannelType(meta.ChannelType)
	}

	return resolved
}
