package openai

import (
	"encoding/json"
	"slices"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/common/builtinname"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// openRouterSearchSettings are the parameters of OpenRouter's web search server tool
// that the other API formats have too.
// Source: https://openrouter.ai/docs/guides/features/server-tools/web-search
type openRouterSearchSettings struct {
	MaxUses         *int64              `json:"max_uses,omitempty"`
	ContextSize     *string             `json:"search_context_size,omitempty"`
	AllowedDomains  []string            `json:"allowed_domains,omitempty"`
	ExcludedDomains []string            `json:"excluded_domains,omitempty"`
	UserLocation    *model.UserLocation `json:"user_location,omitempty"`
}

// lowerOpenRouterSearch declares a web search that was converted from another API
// format as OpenRouter's server tool, the only form there that has a limit on uses.
// Tools a Chat caller declared itself keep their definition. Parameters: metaInfo
// identifies the channel and request is changed in place. Returns: an encoding error.
func lowerOpenRouterSearch(metaInfo *meta.Meta, request *model.GeneralOpenAIRequest) error {
	if metaInfo == nil || metaInfo.ChannelType != channeltype.OpenRouter {
		return nil
	}
	for i, tool := range request.Tools {
		if len(tool.Raw) > 0 || tool.Function != nil || builtinname.Normalize(tool.Type) != "web_search" {
			continue
		}
		settings := openRouterSearchSettings{MaxUses: tool.MaxUses, ContextSize: tool.SearchContextSize, UserLocation: tool.UserLocation}
		if tool.Filters != nil {
			settings.AllowedDomains = tool.Filters.AllowedDomains
			settings.ExcludedDomains = slices.Concat(tool.Filters.BlockedDomains, tool.Filters.DisallowedDomains)
		}
		raw, err := json.Marshal(map[string]openRouterSearchSettings{"parameters": settings})
		if err != nil {
			return errors.Wrap(err, "encode OpenRouter search settings")
		}
		request.Tools[i] = model.Tool{Type: "openrouter:web_search", DeclaredType: tool.CallerType(), MaxUses: tool.MaxUses, Raw: raw}
	}
	return nil
}
