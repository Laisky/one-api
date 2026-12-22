package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/xai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// xaiSearchType is the type of xAI's search of posts and profiles.
const xaiSearchType = "x_search"

// XAIToolsAdaptor serves a Chat Completions or Claude Messages request that declares
// tools which xAI runs itself. Only xAI's Responses API runs them, so the request is
// converted to that API and the answer back. Prices and everything else are xAI's.
// meta.Meta.ServerToolsOnResponses tells the shared code about such an attempt.
type XAIToolsAdaptor struct {
	xai.Adaptor
}

// XAIServerTool reports whether xAI runs a tool itself. Parameters: toolType is a tool
// type of any API format. Returns: the type in xAI's Responses API and true, or false
// for tools that the caller runs and for tools xAI does not have.
func XAIServerTool(toolType string) (string, bool) {
	if _, ok := hostedSearchType(toolType); ok {
		return webSearchToolType, true
	}
	switch normalized := strings.ToLower(strings.TrimSpace(toolType)); normalized {
	case xaiSearchType, "code_interpreter", "file_search":
		return normalized, true
	default:
		return "", false
	}
}

// GetRequestURL returns the URL of xAI's Responses API. Parameters: info identifies the
// channel. Returns: the URL and a nil error.
func (a *XAIToolsAdaptor) GetRequestURL(info *meta.Meta) (string, error) {
	return GetFullRequestURL(info.BaseURL, "/v1/responses", info.ChannelType), nil
}

// ConvertRequest converts a Chat request into xAI's Responses request. Parameters: c is
// the request context, relayMode the caller's API and request the canonical request.
// Returns: the *ResponseAPIRequest, or a conversion error.
func (a *XAIToolsAdaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	if _, err := a.Adaptor.ConvertRequest(c, relayMode, request); err != nil {
		return nil, errors.Wrap(err, "apply xAI request controls")
	}
	converted, err := xaiResponsesRequest(c, request)
	if err != nil {
		return nil, err
	}
	c.Set(ctxkey.ConvertedRequest, converted)
	return converted, nil
}

// ConvertClaudeRequest converts a Messages request into xAI's Responses request.
// Parameters: c is the request context and request the caller's. Returns: the
// *ResponseAPIRequest, or a conversion error.
func (a *XAIToolsAdaptor) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	chat, err := a.Adaptor.ConvertClaudeRequest(c, request)
	if err != nil {
		return nil, errors.Wrap(err, "convert Claude request")
	}
	canonical, ok := chat.(*model.GeneralOpenAIRequest)
	if !ok {
		return nil, errors.Errorf("converted Claude request has type %T", chat)
	}
	return a.ConvertRequest(c, meta.GetByContext(c).Mode, canonical)
}

// DoRequest sends the converted request. Parameters and returns are those of
// adaptor.Adaptor.DoRequest.
func (a *XAIToolsAdaptor) DoRequest(c *gin.Context, info *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	return adaptor.DoRequestHelper(a, c, info, requestBody)
}

// DoResponse converts the Responses answer into the caller's format. Parameters and
// returns are those of adaptor.Adaptor.DoResponse.
func (a *XAIToolsAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *meta.Meta) (*model.Usage, *model.ErrorWithStatusCode) {
	return (&Adaptor{ChannelType: info.ChannelType}).DoResponse(c, resp, info)
}

// xaiResponsesRequest converts a Chat request and adapts what xAI's Responses API
// treats differently from OpenAI's. Parameters: c is the request context and request a
// Chat request whose controls xAI accepts. Returns: the request, or an error for a tool
// definition that cannot be encoded.
func xaiResponsesRequest(c *gin.Context, request *model.GeneralOpenAIRequest) (*ResponseAPIRequest, error) {
	effort := request.ReasoningEffort // the conversion keeps it for OpenAI's models only
	converted := ConvertChatCompletionToResponseAPI(request)
	request.ReasoningEffort = effort
	if effort != nil {
		converted.Reasoning = &model.OpenAIResponseReasoning{Effort: effort}
	}
	converted.Metadata = nil // xAI refuses the field
	// xAI ignores max_tool_calls. Its own limit counts rounds, each of which may run
	// several calls at once, so it bounds the calls only roughly.
	converted.MaxTurns, converted.MaxToolCalls = converted.MaxToolCalls, nil
	if choice, ok := converted.ToolChoice.(map[string]any); ok && stringFromAny(choice["type"]) != "function" {
		lg := gmw.GetLogger(c)
		lg.Debug("xAI cannot be forced to use one of its own tools, letting the model choose", zap.String("model", request.Model))
		converted.ToolChoice = "auto"
	}

	converted.Tools = slices.DeleteFunc(converted.Tools, func(tool ResponseAPITool) bool {
		_, own := XAIServerTool(tool.Type)
		return own
	})
	tools, searches := request.Tools, false
	for _, tool := range tools {
		kind, own := XAIServerTool(tool.Type)
		if !own || (kind != webSearchToolType && len(tool.Raw) == 0) {
			continue // the caller of the conversion refuses a tool that is missing
		}
		definition, err := xaiToolDefinition(kind, tool, request.WebSearchOptions)
		if err != nil {
			return nil, err
		}
		searches = searches || kind == webSearchToolType
		converted.Tools = append(converted.Tools, ResponseAPITool{Type: kind, ProviderDefinition: definition})
	}
	if request.WebSearchOptions != nil && !searches {
		definition, err := xaiToolDefinition(webSearchToolType, model.Tool{}, request.WebSearchOptions)
		if err != nil {
			return nil, err
		}
		converted.Tools = append(converted.Tools, ResponseAPITool{Type: webSearchToolType, ProviderDefinition: definition})
	}
	return converted, nil
}

// xaiToolDefinition returns the definition of one of xAI's own tools. Settings in the
// caller's definition that only xAI knows are kept. Parameters: kind is the tool's type
// at xAI, tool the Chat tool and options the request's web_search_options, which apply
// to a search without settings of its own. Returns: the JSON definition, or an encoding
// error.
// Source: https://docs.grok.com/developers/tools/web-search
func xaiToolDefinition(kind string, tool model.Tool, options *model.WebSearchOptions) (json.RawMessage, error) {
	fields := map[string]any{}
	if len(tool.Raw) > 0 {
		if err := json.Unmarshal(tool.Raw, &fields); err != nil {
			return nil, errors.Wrapf(err, "decode %s definition", kind)
		}
	}
	for _, foreign := range []string{"name", "function", "max_uses", "cache_control", "defer_loading"} {
		delete(fields, foreign)
	}
	fields["type"] = kind
	if kind == webSearchToolType {
		delete(fields, "search_context_size") // xAI refuses the field
		search, _ := convertHostedSearchTool(model.Tool{Type: kind, SearchContextSize: tool.SearchContextSize,
			Filters: tool.Filters, UserLocation: tool.UserLocation}, options)
		if search.UserLocation != nil {
			fields["user_location"] = search.UserLocation
		}
		if search.Filters != nil {
			filters, _ := fields["filters"].(map[string]any)
			if filters == nil {
				filters = map[string]any{}
			}
			if len(search.Filters.AllowedDomains) > 0 {
				filters["allowed_domains"] = search.Filters.AllowedDomains
			}
			// The other names of the list are OpenAI's and Anthropic's.
			if excluded := slices.Concat(search.Filters.BlockedDomains, search.Filters.DisallowedDomains); len(excluded) > 0 {
				filters["excluded_domains"] = excluded
			}
			delete(filters, "blocked_domains")
			delete(filters, "disallowed_domains")
			if fields["filters"] = filters; len(filters) == 0 {
				delete(fields, "filters")
			}
		}
	}
	definition, err := json.Marshal(fields)
	return definition, errors.Wrapf(err, "encode %s definition", kind)
}

// providerRunCalls tells apart the calls that the provider ran itself and those the
// caller has to answer. xAI lists each call of its x_search as the call of a custom
// tool. Parameters: c holds the converted request. Returns: a function that reports
// whether the custom tool of that name ran at the provider.
func providerRunCalls(c *gin.Context) func(name string) bool {
	converted, _ := c.Get(ctxkey.ConvertedRequest)
	request, _ := converted.(*ResponseAPIRequest)
	searches, declared := false, map[string]bool{}
	if request != nil {
		for _, tool := range request.Tools {
			searches = searches || tool.Type == xaiSearchType
			if tool.Type == customToolType {
				declared[tool.Name] = true
			}
		}
	}
	return func(name string) bool { return searches && !declared[name] }
}

// withoutProviderCalls removes the calls the provider ran itself, which a Chat client
// would try to answer. Parameters: c holds the converted request and output is the
// answer's, which stays unchanged. Returns: the items for the client.
func withoutProviderCalls(c *gin.Context, output []OutputItem) []OutputItem {
	ranByProvider := providerRunCalls(c)
	return slices.DeleteFunc(slices.Clone(output), func(item OutputItem) bool {
		return item.Type == customToolCallType && ranByProvider(item.Name)
	})
}
