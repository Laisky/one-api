package gemini

import (
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	channelhelper "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/builtinname"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// GoogleSearchSettings are the settings of the two web searches. Only Vertex AI has them.
type GoogleSearchSettings struct {
	ExcludeDomains []string `json:"excludeDomains,omitempty"`
}

// GoogleTool is one tool of a request that Google runs itself.
type GoogleTool struct {
	// Name is the canonical name, which selects the price, and Spelling what the caller
	// wrote.
	Name, Spelling string
}

// googleToolTypes maps the tool types of the three API formats to canonical names. The web
// search types are known to builtinname.
var googleToolTypes = map[string]string{
	"google_search":            realtime.HostedWebSearch,
	"code_interpreter":         realtime.HostedCodeExecution,
	"code_execution":           realtime.HostedCodeExecution,
	"web_fetch":                realtime.HostedURLContext,
	"url_context":              realtime.HostedURLContext,
	"google_maps":              realtime.HostedMaps,
	"google_maps_grounding":    realtime.HostedMaps,
	"enterprise_web_search":    realtime.HostedEnterpriseSearch,
	"web_grounding_enterprise": realtime.HostedEnterpriseSearch,
}

// GoogleToolName returns the canonical name of a tool type that Google serves on its own
// API. Parameters: toolType is the declared type in any API format. Returns: "" for every
// other type.
func GoogleToolName(toolType string) string {
	kind := builtinname.Normalize(toolType)
	if kind == "" {
		kind = strings.ToLower(strings.TrimSpace(toolType))
	}
	if kind == "web_search" {
		return realtime.HostedWebSearch
	}
	return googleToolTypes[kind]
}

// declinesTools reports whether a request forbids every tool call. Parameters: choice is
// its tool_choice in any API format.
func declinesTools(choice any) bool {
	if fields, ok := choice.(map[string]any); ok {
		choice = fields["type"]
	}
	mode, _ := choice.(string)
	return strings.EqualFold(strings.TrimSpace(mode), "none")
}

// DeclaredGoogleTools lists the tools of a Chat request that Google is to run, each once and
// in the order of the request. Parameters: request is the canonical request, whose functions
// may include gateway tools that replaced a hosted one, modelName is the mapped model and
// vertex selects Vertex AI instead of the Gemini Developer API. Returns: the tools, none when
// tool_choice forbids them, or a refusal (HTTP 400) of a tool, setting or combination that
// Google does not document for the model.
func DeclaredGoogleTools(request *model.GeneralOpenAIRequest, modelName string, vertex bool) ([]GoogleTool, error) {
	if request == nil || declinesTools(request.ToolChoice) {
		return nil, nil
	}
	var tools []GoogleTool
	functions := len(request.Functions) > 0
	searches := false
	add := func(name, spelling string) {
		if !slices.ContainsFunc(tools, func(known GoogleTool) bool { return known.Name == name }) {
			tools = append(tools, GoogleTool{Name: name, Spelling: strings.TrimSpace(spelling)})
		}
	}
	for _, tool := range request.Tools {
		if tool.Function != nil {
			functions = true
			searches = searches || tool.Function.Name == realtime.HostedWebSearch
			continue
		}
		if name := GoogleToolName(tool.Type); name != "" {
			add(name, tool.CallerType())
		}
	}
	// A function named web_search, such as a gateway tool, runs the search itself.
	if request.WebSearchOptions != nil && !searches {
		add(realtime.HostedWebSearch, "web_search_options")
	}
	if len(tools) == 0 {
		return nil, nil
	}
	if err := refuseGoogleTools(tools, functions, modelName, vertex); err != nil {
		return nil, err
	}
	if _, err := googleSearchDomains(request, vertex); err != nil {
		return nil, err
	}
	return tools, nil
}

// refuseGoogleTools checks the documented support of tools and of their combination.
// Parameters: tools are the declared tools, functions reports functions beside them, and
// modelName and vertex name the target. Returns: a refusal that names the tool, or nil.
// Sources, read 2026-12-22: https://aistudio.google.com/docs/tool-combination and
// https://docs.cloud.google.com/gemini/platform/models/tools/grounding/grounding-with-google-search.
func refuseGoogleTools(tools []GoogleTool, functions bool, modelName string, vertex bool) error {
	name := strings.ToLower(strings.TrimSpace(modelName))
	entry, listed := geminiOpenaiCompatible.ModelRatios[name]
	// The catalog lists the search of every model that has one; the gateway has no search
	// contract for Helium and Nano Banana 2.1.
	supported := strings.HasPrefix(name, "gemini-") && !geminiOpenaiCompatible.IsGeminiHeliumModel(name) &&
		!geminiOpenaiCompatible.IsGeminiNanoBanana21Model(name) && (!listed || slices.Contains(entry.SupportedFeatures, "web_search"))
	for _, tool := range tools {
		switch {
		case !supported, tool.Name != realtime.HostedWebSearch && geminiOpenaiCompatible.IsGeminiImageGenerationModel(name):
			return refuseGoogleTool("tool %q is not supported by %s; remove it or use another model", tool.Spelling, modelName)
		case tool.Name == realtime.HostedEnterpriseSearch && !vertex:
			return refuseGoogleTool("tool %q is only offered by Vertex AI; use web_search on this channel", tool.Spelling)
		case functions:
			return refuseGoogleTool("tool %q cannot be combined with functions on this channel; send them in separate requests", tool.Spelling)
		case vertex && len(tools) > 1 && tool.Name == realtime.HostedCodeExecution:
			return refuseGoogleTool("tool %q cannot be combined with search tools on Vertex AI; send them in separate requests", tool.Spelling)
		}
	}
	return nil
}

// refuseGoogleTool returns a client error. Parameters: format and args are the message.
func refuseGoogleTool(format string, args ...any) error {
	return channelhelper.UnbillableRequestControl(errors.Errorf(format, args...))
}

// googleSearchDomains reads the domain filters of the web search. Parameters: request is the
// Chat request and vertex selects Vertex AI. Returns: the domains to leave out, or a refusal
// of a filter that Google has no field for, because ignoring one would return its sources.
func googleSearchDomains(request *model.GeneralOpenAIRequest, vertex bool) ([]string, error) {
	search, err := openai.ChatWebSearchRequest(request)
	if err != nil {
		return nil, channelhelper.UnbillableRequestControl(err)
	}
	if search == nil || search.Tool.Filters == nil {
		return nil, nil
	}
	filters := search.Tool.Filters
	if len(filters.AllowedDomains) > 0 {
		return nil, refuseGoogleTool("allowed_domains of tool %q is not supported by Google Search", search.Spelling)
	}
	excluded := append(append([]string(nil), filters.BlockedDomains...), filters.DisallowedDomains...)
	if len(excluded) > 0 && !vertex {
		return nil, refuseGoogleTool("blocked_domains of tool %q is only supported on Vertex AI", search.Spelling)
	}
	return excluded, nil
}

// ConfigureGoogleTools adds the declared Google tools to a native request. It must follow the
// conversion of functions and of tool_choice. Google offers no way to force one of its tools,
// so a tool_choice that names or requires one leaves the decision to the model. Parameters:
// converted is the native request, request the Chat request it comes from, modelName the
// mapped model and vertex selects Vertex AI. Returns: the refusal of DeclaredGoogleTools.
func ConfigureGoogleTools(converted *ChatRequest, request *model.GeneralOpenAIRequest, modelName string, vertex bool) error {
	tools, err := DeclaredGoogleTools(request, modelName, vertex)
	if err != nil || len(tools) == 0 {
		return err
	}
	excluded, err := googleSearchDomains(request, vertex)
	if err != nil {
		return err
	}
	for _, tool := range tools {
		var native ChatTools
		switch tool.Name {
		case realtime.HostedWebSearch:
			native.GoogleSearch = &GoogleSearchSettings{ExcludeDomains: excluded}
		case realtime.HostedEnterpriseSearch:
			native.EnterpriseWebSearch = &GoogleSearchSettings{ExcludeDomains: excluded}
		case realtime.HostedMaps:
			native.GoogleMaps = &struct{}{}
		case realtime.HostedCodeExecution:
			native.CodeExecution = &struct{}{}
		case realtime.HostedURLContext:
			native.URLContext = &struct{}{}
		}
		converted.Tools = append(converted.Tools, native)
	}
	converted.ToolConfig = nil // it only governs functions, and there are none beside these tools
	return nil
}

// WithoutGoogleToolChoice returns the request without a tool_choice that only Google tools
// could satisfy. Parameters: request is the Chat request. Returns: request itself when it
// declares functions or no Google tool, otherwise a copy.
func WithoutGoogleToolChoice(request *model.GeneralOpenAIRequest) *model.GeneralOpenAIRequest {
	google := request.WebSearchOptions != nil
	for _, tool := range request.Tools {
		if tool.Function != nil {
			return request
		}
		google = google || GoogleToolName(tool.Type) != ""
	}
	if !google || request.ToolChoice == nil || declinesTools(request.ToolChoice) {
		return request
	}
	free := *request
	free.ToolChoice = nil
	return &free
}

// promptTokens returns the input of a receipt: the prompt and what Google's tools added to
// it, which is billed as input too. It takes no parameters.
func (u *UsageMetadata) promptTokens() int {
	return max(u.PromptTokenCount, 0) + max(u.ToolUsePromptTokenCount, 0)
}
