package openai

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/image"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/alibailian"
	"github.com/Laisky/one-api/relay/adaptor/baiduv2"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/doubao"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/adaptor/minimax"
	"github.com/Laisky/one-api/relay/adaptor/novita"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// azureRequiresResponseAPI reports whether an Azure model uses the tool-safe
// Responses path. It preserves GPT-5 routing and recognizes only the published
// GPT-6 IDs; arbitrary deployment names must not inherit a model contract.
// Verified 2026-09-30: https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/models-sold-directly-by-azure
func azureRequiresResponseAPI(modelName string) bool {
	normalized := normalizedModelName(modelName)
	if strings.HasPrefix(normalized, "gpt-5") {
		return true
	}
	switch normalized {
	case "gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-6.1-sol", "gpt-6.2-astra", "gpt-6.2-sol":
		return true
	default:
		return false
	}
}

// AzureRequiresResponseAPI reports whether an Azure deployment must be called via the Response API surface.
// Exposed so controllers can keep conversion heuristics in sync with the adaptor's routing logic.
func AzureRequiresResponseAPI(modelName string) bool {
	return azureRequiresResponseAPI(modelName)
}

// ShouldForceResponseAPI reports whether this adaptor sends a Chat
// Completions request to the provider's Responses API surface, so callers
// that bypass ConvertRequest (raw Chat passthrough) can keep the wire format in
// sync with the adaptor's routing. Parameter metaInfo is the attempt metadata.
// It returns true when the upstream request must be a Responses body.
func ShouldForceResponseAPI(metaInfo *meta.Meta) bool {
	return shouldForceResponseAPI(metaInfo)
}

// RequiresNativeEmbeddingBody reports whether an embeddings request must be
// converted to a provider-native body instead of forwarding the OpenAI
// payload, so callers that bypass ConvertRequest (raw passthrough) keep the
// wire format in sync. Parameters: metaInfo is the attempt metadata (nil
// allowed). It returns true for Doubao vision embedding models, which Ark
// serves only on /api/v3/embeddings/multimodal with its own body and answer.
func RequiresNativeEmbeddingBody(metaInfo *meta.Meta) bool {
	return metaInfo != nil && metaInfo.Mode == relaymode.Embeddings &&
		metaInfo.ChannelType == channeltype.Doubao && doubao.IsMultimodalEmbeddingModel(metaInfo.ActualModelName)
}

// fallsBackToChat reports whether a client's Responses request was converted to Chat for an
// upstream that has no Responses API. Parameters: metaInfo is the attempt metadata.
// Returns: false also when the upstream has the API and only the gateway needed the
// conversion, for its own tools or a stored conversation.
func fallsBackToChat(metaInfo *meta.Meta) bool {
	return metaInfo.ResponseAPIFallback && !metaInfo.NativeResponsesUpstream
}

// shouldForceResponseAPI reports whether the upstream request must use the Response API surface.
func shouldForceResponseAPI(metaInfo *meta.Meta) bool {
	if metaInfo == nil {
		return false
	}
	switch metaInfo.ChannelType {
	case channeltype.OpenAI:
		if fallsBackToChat(metaInfo) {
			return false
		}
		return !IsModelsOnlySupportedByChatCompletionAPI(metaInfo.ActualModelName)
	case channeltype.Azure:
		return azureRequiresResponseAPI(metaInfo.ActualModelName)
	case channeltype.OpenAICompatible:
		if fallsBackToChat(metaInfo) {
			return false
		}
		if openai_compatible.IsGitHubModelsBaseURL(metaInfo.BaseURL) {
			return false
		}
		return channeltype.UseOpenAICompatibleResponseAPI(metaInfo.Config.APIFormat)
	case channeltype.XAI:
		return metaInfo.ServerToolsOnResponses
	default:
		return false
	}
}

func normalizedModelName(modelName string) string {
	return strings.ToLower(strings.TrimSpace(modelName))
}

func (a *Adaptor) Init(meta *meta.Meta) {
	a.ChannelType = meta.ChannelType
}

func (a *Adaptor) GetRequestURL(meta *meta.Meta) (string, error) {
	switch meta.ChannelType {
	case channeltype.Azure:
		return azureRequestURL(meta)
	case channeltype.OpenAICompatible:
		return openAICompatibleRequestURL(meta), nil
	case channeltype.Minimax:
		return minimax.GetRequestURL(meta)
	case channeltype.Doubao:
		return doubao.GetRequestURL(meta)
	case channeltype.Novita:
		return novita.GetRequestURL(meta)
	case channeltype.BaiduV2:
		return baiduv2.GetRequestURL(meta)
	case channeltype.AliBailian:
		return alibailian.GetRequestURL(meta)
	case channeltype.GeminiOpenAICompatible:
		return geminiOpenaiCompatible.GetRequestURL(meta)
	}

	path, _, _ := strings.Cut(meta.RequestURLPath, "?")
	fromClaude := path == "/v1/messages"
	switch {
	case meta.ChannelType == channeltype.OpenAI && shouldForceResponseAPI(meta) &&
		(fromClaude || meta.Mode == relaymode.ChatCompletions || meta.Mode == relaymode.ClaudeMessages):
		path = "/v1/responses"
	case fromClaude:
		path = "/v1/chat/completions"
	default:
		path = meta.RequestURLPath
	}
	return GetFullRequestURL(meta.BaseURL, path, meta.ChannelType), nil
}

// azureRequestURL builds the URL of a request to an Azure deployment. Parameters: meta is
// the attempt metadata. Returns: the URL, or an error without a deployment name.
func azureRequestURL(meta *meta.Meta) (string, error) {
	deployment := meta.ActualModelName
	if strings.TrimSpace(deployment) == "" {
		return "", errors.Errorf("azure request url build failed: empty ActualModelName for path %q", meta.RequestURLPath)
	}

	onResponses := azureRequiresResponseAPI(deployment)
	version := meta.Config.APIVersion
	if strings.HasPrefix(deployment, "o1") || strings.HasPrefix(deployment, "o3") || strings.HasPrefix(deployment, "o4") {
		version = "2025-04-01-preview"
	} else if onResponses {
		version = "v1"
	}

	if meta.Mode == relaymode.ImagesGenerations {
		return fmt.Sprintf("%s/openai/deployments/%s/images/generations?api-version=%s", meta.BaseURL, deployment, version), nil
	}
	if onResponses || meta.Mode == relaymode.ResponseAPI {
		path := "/openai/v1/responses"
		if strings.TrimSpace(version) != "" {
			path += "?api-version=" + version
		}
		return GetFullRequestURL(meta.BaseURL, path, meta.ChannelType), nil
	}

	path, _, _ := strings.Cut(meta.RequestURLPath, "?")
	// Claude Messages requests are converted to Chat Completions for Azure
	// OpenAI deployments; Foundry exposes no deployment-scoped /messages route.
	if strings.TrimSpace(path) == "" || path == "/v1/messages" {
		path = "/v1/chat/completions"
	}
	task := strings.TrimPrefix(strings.TrimPrefix(path, "/"), "v1/")
	path = fmt.Sprintf("/openai/deployments/%s/%s?api-version=%s", deployment, task, version)
	return GetFullRequestURL(meta.BaseURL, path, meta.ChannelType), nil
}

// openAICompatibleRequestURL builds the URL of a request to an OpenAI-compatible channel,
// whose configured API format decides between Chat and Responses. Parameters: meta is the
// attempt metadata. Returns: the URL.
func openAICompatibleRequestURL(meta *meta.Meta) string {
	path, query := strings.TrimSpace(meta.RequestURLPath), ""
	if at := strings.Index(path, "?"); at >= 0 {
		path, query = path[:at], path[at:]
	}

	switch meta.Mode {
	case relaymode.ChatCompletions, relaymode.ClaudeMessages, relaymode.ResponseAPI:
		if shouldForceResponseAPI(meta) {
			path = "/v1/responses"
		} else if path == "/" || path == "/v1/responses" || path == "/v1/messages" {
			path = "/v1/chat/completions"
		}
	}

	if meta.Mode != relaymode.Proxy && openai_compatible.IsGitHubModelsBaseURL(meta.BaseURL) {
		path = openai_compatible.NormalizeGitHubRequestPath(path, meta.Mode)
	} else if path == "" {
		path = "/v1/chat/completions"
	}
	return GetFullRequestURL(meta.BaseURL, path+query, meta.ChannelType)
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error {
	adaptor.SetupCommonRequestHeader(c, req, meta)
	if meta.ChannelType == channeltype.Azure {
		req.Header.Set("api-key", meta.APIKey)
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+meta.APIKey)
	if meta.ChannelType == channeltype.OpenRouter {
		req.Header.Set("HTTP-Referer", "https://github.com/Laisky/one-api")
		req.Header.Set("X-Title", "One API")
	}
	return nil
}

func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}

	metaInfo := meta.GetByContext(c)
	if metaInfo != nil && (relayMode == relaymode.ChatCompletions || relayMode == relaymode.ClaudeMessages) {
		metaInfo.EnsureActualModelName(request.Model)
		if err := validateChatAudioInput(metaInfo.ChannelType, metaInfo.ActualModelName, request.Messages); err != nil {
			return nil, errors.Wrap(err, "validate native OpenAI Chat input")
		}
	}
	if relayMode == relaymode.Embeddings && RequiresNativeEmbeddingBody(metaInfo) {
		converted, err := doubao.ConvertMultimodalEmbeddingRequest(c, request)
		if err != nil {
			return nil, errors.Wrap(err, "convert doubao multimodal embedding request")
		}
		return converted, nil
	}
	lg := gmw.GetLogger(c)
	// Scope before any Chat-to-Responses conversion copies the key.
	ScopePromptCacheKey(lg, metaInfo, &request.PromptCacheKey, "chat_completions")
	restateForStrictUpstreams(c, metaInfo, request)

	if err := a.admitRequestServiceTier(c, metaInfo, relayMode, &request.ServiceTier); err != nil {
		return nil, errors.Wrap(err, "admit request service tier")
	}

	if relayMode == relaymode.ResponseAPI {
		if err := a.applyRequestTransformations(metaInfo, request); err != nil {
			return nil, errors.Wrap(err, "apply request transformations for Response API")
		}
		logConvertedRequest(c, metaInfo, relayMode, request)
		return request, nil
	}

	if err := a.applyRequestTransformations(metaInfo, request); err != nil {
		return nil, errors.Wrap(err, "apply request transformations")
	}

	if (relayMode == relaymode.ChatCompletions || relayMode == relaymode.ClaudeMessages) &&
		shouldForceResponseAPI(metaInfo) {
		if unsupportedFieldCount := countResponseAPIUnsupportedContentFields(request.Messages); unsupportedFieldCount > 0 && lg != nil {
			modelName := ""
			if metaInfo != nil {
				modelName = metaInfo.ActualModelName
			}
			// The request-scoped logger already carries the channel identity.
			lg.Debug("dropping unsupported content fields before response api conversion",
				zap.Int("unsupported_field_count", unsupportedFieldCount),
				zap.String("model", modelName),
			)
		}
		responseAPIRequest := ConvertChatCompletionToResponseAPI(request)
		if metaInfo.ChannelType == channeltype.OpenAI {
			if err := lowerChatAudioInput(metaInfo.ActualModelName, responseAPIRequest.Input); err != nil {
				return nil, errors.Wrap(err, "convert Chat audio input")
			}
		}
		c.Set(ctxkey.ConvertedRequest, responseAPIRequest)
		metaInfo.RequestURLPath = "/v1/responses"
		meta.Set2Context(c, metaInfo)
		logConvertedRequest(c, metaInfo, relayMode, responseAPIRequest)
		return responseAPIRequest, nil
	}

	if err := lowerOpenRouterSearch(metaInfo, request); err != nil {
		return nil, errors.WithStack(err)
	}
	logConvertedRequest(c, metaInfo, relayMode, request)
	return request, nil
}

// restateForStrictUpstreams rewrites what strict upstream validators refuse: DeepSeek's
// history rules and tool names outside the common character set. Parameters: c is the
// request context, which keeps the original names; metaInfo is the attempt metadata;
// request is changed in place.
func restateForStrictUpstreams(c *gin.Context, metaInfo *meta.Meta, request *model.GeneralOpenAIRequest) {
	lg := gmw.GetLogger(c)
	if shouldNormalizeToolMessageContentForDeepSeek(metaInfo, request) {
		normalizeClaudeThinkingForDeepSeek(lg, request)
		enforceDeepSeekHistoryContract(lg, request)
		normalizeDeepSeekToolMessageContent(lg, request)
	}
	if rewrites := toolnamesafe.SanitizeRequestToolNames(c, request); rewrites > 0 {
		lg.Debug("sanitized tool/function names for strict upstream validators",
			zap.String("model", request.Model),
			zap.Int("rewritten_count", rewrites),
		)
	}
}

// generatesTokens reports whether a relay mode asks the provider to generate
// tokens, so its request carries a completion limit (the client's, renamed to
// max_completion_tokens, or DEFAULT_MAX_TOKEN). Embeddings, moderation and
// rerank requests generate none and are forwarded without one, since
// providers that validate those endpoints strictly reject an unknown limit.
// Parameters: mode is the relaymode of the request. Returns: false only for
// the non-generating modes.
func generatesTokens(mode int) bool {
	switch mode {
	case relaymode.Embeddings, relaymode.Moderations, relaymode.Rerank:
		return false
	default:
		return true
	}
}

// applyRequestTransformations rewrites a Chat request in place into the form the channel's
// provider takes: its output limit, reasoning and sampling controls, search tool, tool
// choice, schemas and images. Parameters: meta is the attempt metadata; request is the
// request. Returns: an error when a control or an inline image cannot be sent.
func (a *Adaptor) applyRequestTransformations(meta *meta.Meta, request *model.GeneralOpenAIRequest) error {
	meta.EnsureActualModelName(request.Model)
	modelName := meta.ActualModelName
	if strings.TrimSpace(modelName) == "" {
		modelName = request.Model
	}

	if meta.ChannelType == channeltype.OpenRouter {
		applyOpenRouterDefaults(request)
	}
	openai_compatible.RequestStreamUsage(request)
	if generatesTokens(meta.Mode) {
		stateCompletionLimit(request)
	}

	isGemini4 := meta.ChannelType == channeltype.GeminiOpenAICompatible && geminiOpenaiCompatible.IsGemini4Model(normalizedModelName(modelName))
	switch {
	case isGemini4:
		if err := applyGemini4CompatibleReasoning(modelName, request); err != nil {
			return errors.Wrap(err, "apply Gemini compatible controls")
		}
	case isModelSupportedReasoning(modelName):
		applyReasoningControls(meta, modelName, request)
	default:
		request.ReasoningEffort = nil
	}

	if isWebSearchModel(modelName) {
		request.Temperature = nil
		request.TopP = nil
		request.PresencePenalty = nil
		request.N = nil
		request.FrequencyPenalty = nil
	}
	applySearchAndToolChoice(meta, modelName, request)
	normalizeRequestSchemas(request, meta.ChannelType, modelName, isGemini4)

	if request.Stream && !config.EnforceIncludeUsage && strings.HasSuffix(request.Model, "-audio") {
		return errors.New("set ENFORCE_INCLUDE_USAGE=true to enable stream mode for gpt-4o-audio")
	}
	return inlineMessageImages(request.Messages)
}

// applyOpenRouterDefaults asks OpenRouter for the reasoning text and for the configured
// provider order. Parameters: request is changed in place.
func applyOpenRouterDefaults(request *model.GeneralOpenAIRequest) {
	includeReasoning := true
	request.IncludeReasoning = &includeReasoning
	if request.Provider == nil {
		request.Provider = &model.RequestProvider{Sort: config.OpenrouterProviderSort}
	} else if request.Provider.Sort == "" {
		request.Provider.Sort = config.OpenrouterProviderSort
	}
}

// stateCompletionLimit moves the client's output limit to max_completion_tokens and states
// the fallback limit without one. Parameters: request is changed in place.
func stateCompletionLimit(request *model.GeneralOpenAIRequest) {
	if limit := request.MaxTokens; limit != 0 {
		request.MaxCompletionTokens = &limit
		request.MaxTokens = 0
	}
	if request.MaxCompletionTokens == nil || *request.MaxCompletionTokens <= 0 {
		limit := request.FallbackMaxTokens()
		request.MaxCompletionTokens = &limit
	}
}

// applyReasoningControls states the effort of a reasoning model and removes the sampling
// controls and system messages it would refuse. Parameters: meta is the attempt metadata;
// modelName is the served model; request is changed in place.
func applyReasoningControls(meta *meta.Meta, modelName string, request *model.GeneralOpenAIRequest) {
	// Sampling depends on the effective effort, not merely on whether the
	// model is capable of reasoning. Preserve explicit zero values at none.
	request.ReasoningEffort = normalizeReasoningEffortForModel(modelName, statedReasoningEffort(request))
	if !modelSupportsSampling(modelName, request.ReasoningEffort) {
		onResponses := meta.Mode == relaymode.ResponseAPI ||
			(meta.ChannelType == channeltype.OpenAI && !IsModelsOnlySupportedByChatCompletionAPI(modelName)) ||
			(meta.ChannelType == channeltype.Azure && azureRequiresResponseAPI(modelName))
		request.TopP = nil
		request.Temperature = nil
		if !onResponses {
			temperature := float64(1)
			request.Temperature = &temperature
		}
	}

	// Preserve historical Chat-route reasoning semantics, but keep system
	// messages on every Responses-converted route (native OpenAI, Azure and
	// OpenAI-compatible Responses channels): the converter moves the leading
	// system message into the upstream instructions field, which the
	// Responses API accepts for every model it serves. Only the legacy
	// o1-preview/o1-mini snapshots reject system and developer roles.
	if shouldForceResponseAPI(meta) && !legacyReasoningRejectsSystemRole(modelName) {
		return
	}
	var kept []model.Message
	for _, message := range request.Messages {
		if message.Role != "system" {
			kept = append(kept, message)
		}
	}
	request.Messages = kept
}

// applySearchAndToolChoice adds the hosted search tool a request asks for and writes its
// tool choice in the form of the API it is sent to. Parameters: meta is the attempt
// metadata; modelName is the served model; request is changed in place.
func applySearchAndToolChoice(meta *meta.Meta, modelName string, request *model.GeneralOpenAIRequest) {
	converted := shouldForceResponseAPI(meta)
	onResponses := converted || meta.Mode == relaymode.ResponseAPI
	// Only OpenAI knows this tool. Other Chat providers would refuse it or run a paid
	// search beside the one the caller asked for.
	takesSearchTool := onResponses || meta.ChannelType == channeltype.OpenAI || meta.ChannelType == channeltype.Azure
	if takesSearchTool && (isDeepResearchModel(modelName) || request.WebSearchOptions != nil) {
		ensureWebSearchTool(request)
	}

	// The Responses conversion maps a forced hosted search itself; as a function
	// choice it would name no function.
	if request.ToolChoice == nil || converted && choosesHostedSearch(request.ToolChoice) {
		return
	}
	// OpenAI and Azure serve some models through Chat, which needs its own form.
	if onResponses {
		request.ToolChoice, _ = NormalizeToolChoiceForResponse(request.ToolChoice)
	} else if nested, ok := chatToolChoice(request.ToolChoice); ok {
		request.ToolChoice = nested
	} else {
		request.ToolChoice, _ = NormalizeToolChoice(request.ToolChoice)
	}
}

// normalizeRequestSchemas keeps only the keywords the served model supports in the output
// schema and the tool parameters. Parameters: request is changed in place; channelType and
// modelName select the rules; isGemini4 marks a Gemini 4 request, whose output schema may
// have to stay as it is.
func normalizeRequestSchemas(request *model.GeneralOpenAIRequest, channelType int, modelName string, isGemini4 bool) {
	normalizeParameters := func(function *model.Function) {
		if parameters, ok := function.Parameters.(map[string]any); ok && parameters != nil {
			function.Parameters, _ = NormalizeStructuredJSONSchemaForModel(parameters, channelType, modelName)
		}
	}

	if format := request.ResponseFormat; format != nil && format.JsonSchema != nil {
		// Lossless native-schema provenance follows the actual schema through MCP
		// retries and shallow copies. Ordinary formats retain the legacy policy.
		if !isGemini4 || !format.JsonSchema.PreservesNativeConstraintsFor(channelType) {
			format.JsonSchema.Schema, _ = NormalizeStructuredJSONSchemaForModel(format.JsonSchema.Schema, channelType, modelName)
		}
	}
	for i := range request.Functions {
		normalizeParameters(&request.Functions[i])
	}
	for _, tool := range request.Tools {
		if tool.Function != nil {
			normalizeParameters(tool.Function)
		}
	}
}

// inlineMessageImages replaces the image URLs of messages by data URLs, keeping a URL that
// cannot be read for the provider to fetch. Parameters: messages is changed in place.
// Returns: an error when an inline image is not a valid one.
func inlineMessageImages(messages []model.Message) error {
	const inline = "data:image/"
	for i := range messages {
		parts := messages[i].ParseContent()
		changed := false
		for _, part := range parts {
			if part.Type != model.ContentTypeImageURL || part.ImageURL == nil {
				continue
			}
			if url := part.ImageURL.Url; url != "" && !strings.HasPrefix(url, inline) {
				if dataURL, err := toDataURL(url); err == nil && dataURL != "" {
					part.ImageURL.Url = dataURL
					changed = true
				}
			}
			if strings.HasPrefix(part.ImageURL.Url, inline) {
				if err := image.ValidateDataURLImage(part.ImageURL.Url); err != nil {
					return errors.Wrap(err, "validate inline image data")
				}
			}
		}
		if changed {
			messages[i].Content = parts
		}
	}
	return nil
}

func (a *Adaptor) ConvertImageRequest(_ *gin.Context, request *model.ImageRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	return request, nil
}

func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}

	converted, err := openai_compatible.ConvertClaudeRequestWithUsage(c, request)
	if err != nil {
		return nil, errors.Wrap(err, "convert claude request to openai format")
	}

	openaiRequest, ok := converted.(*model.GeneralOpenAIRequest)
	if !ok {
		return converted, nil
	}

	openaiRequest.Thinking = request.Thinking

	metaInfo := meta.GetByContext(c)
	// The shared Claude converter is used by every OpenAI-compatible adaptor and
	// never carries the key; only this native-aware path scopes and copies it.
	openaiRequest.PromptCacheKey = request.PromptCacheKey
	ScopePromptCacheKey(gmw.GetLogger(c), metaInfo, &openaiRequest.PromptCacheKey, "claude_messages")
	restateForStrictUpstreams(c, metaInfo, openaiRequest)
	if metaInfo != nil && metaInfo.ChannelType == channeltype.GeminiOpenAICompatible {
		metaInfo.EnsureActualModelName(openaiRequest.Model)
		if geminiOpenaiCompatible.IsGemini4Model(normalizedModelName(metaInfo.ActualModelName)) {
			if err := a.applyRequestTransformations(metaInfo, openaiRequest); err != nil {
				return nil, errors.Wrap(err, "apply Gemini request transformations for Claude conversion")
			}
		}
	}
	if metaInfo != nil {
		metaInfo.EnsureActualModelName(openaiRequest.Model)
	}
	if err := a.admitRequestServiceTier(c, metaInfo, relaymode.ClaudeMessages, &openaiRequest.ServiceTier); err != nil {
		return nil, errors.Wrap(err, "admit converted Claude service tier")
	}
	if shouldForceResponseAPI(metaInfo) {
		if err := a.applyRequestTransformations(metaInfo, openaiRequest); err != nil {
			return nil, errors.Wrap(err, "apply request transformations for Claude conversion")
		}

		responseAPIRequest := ConvertChatCompletionToResponseAPI(openaiRequest)
		c.Set(ctxkey.ConvertedRequest, responseAPIRequest)
		return responseAPIRequest, nil
	}

	if err := lowerOpenRouterSearch(metaInfo, openaiRequest); err != nil {
		return nil, errors.WithStack(err)
	}
	return openaiRequest, nil
}
