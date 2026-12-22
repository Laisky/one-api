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
		if strings.TrimSpace(meta.ActualModelName) == "" {
			return "", errors.Errorf("azure request url build failed: empty ActualModelName for path %q", meta.RequestURLPath)
		}

		defaultVersion := meta.Config.APIVersion
		if strings.HasPrefix(meta.ActualModelName, "o1") ||
			strings.HasPrefix(meta.ActualModelName, "o4") ||
			strings.HasPrefix(meta.ActualModelName, "o3") {
			defaultVersion = "2025-04-01-preview"
		} else if azureRequiresResponseAPI(meta.ActualModelName) {
			defaultVersion = "v1"
		}

		if meta.Mode == relaymode.ImagesGenerations {
			fullRequestURL := fmt.Sprintf("%s/openai/deployments/%s/images/generations?api-version=%s", meta.BaseURL, meta.ActualModelName, defaultVersion)
			return fullRequestURL, nil
		}

		useResponseAPI := meta.Mode == relaymode.ResponseAPI || azureRequiresResponseAPI(meta.ActualModelName)
		requestPath := meta.RequestURLPath
		if idx := strings.Index(requestPath, "?"); idx >= 0 {
			requestPath = requestPath[:idx]
		}
		// Claude Messages requests are converted to Chat Completions for Azure
		// OpenAI deployments; Foundry exposes no deployment-scoped /messages route.
		if strings.TrimSpace(requestPath) == "" || requestPath == "/v1/messages" {
			requestPath = "/v1/chat/completions"
		}
		if useResponseAPI {
			requestURL := "/openai/v1/responses"
			if strings.TrimSpace(defaultVersion) != "" {
				requestURL = fmt.Sprintf("%s?api-version=%s", requestURL, defaultVersion)
			}
			return GetFullRequestURL(meta.BaseURL, requestURL, meta.ChannelType), nil
		}
		task := strings.TrimPrefix(requestPath, "/")
		task = strings.TrimPrefix(task, "v1/")
		model_ := meta.ActualModelName
		requestURL := fmt.Sprintf("/openai/deployments/%s/%s?api-version=%s", model_, task, defaultVersion)
		return GetFullRequestURL(meta.BaseURL, requestURL, meta.ChannelType), nil
	case channeltype.OpenAICompatible:
		requestPath := strings.TrimSpace(meta.RequestURLPath)
		query := ""
		if idx := strings.Index(requestPath, "?"); idx >= 0 {
			query = requestPath[idx:]
			requestPath = requestPath[:idx]
		}

		format := channeltype.NormalizeOpenAICompatibleAPIFormat(meta.Config.APIFormat)
		isGitHub := openai_compatible.IsGitHubModelsBaseURL(meta.BaseURL)

		if meta.Mode == relaymode.ChatCompletions || meta.Mode == relaymode.ClaudeMessages || meta.Mode == relaymode.ResponseAPI {
			if format == channeltype.OpenAICompatibleAPIFormatResponse && !isGitHub && !fallsBackToChat(meta) {
				requestPath = "/v1/responses"
			} else {
				if requestPath == "" || requestPath == "/" || requestPath == "/v1/responses" || requestPath == "/v1/messages" {
					requestPath = "/v1/chat/completions"
				}
			}
		}

		if isGitHub && meta.Mode != relaymode.Proxy {
			requestPath = openai_compatible.NormalizeGitHubRequestPath(requestPath, meta.Mode)
		} else if requestPath == "" {
			requestPath = "/v1/chat/completions"
		}

		return GetFullRequestURL(meta.BaseURL, requestPath+query, meta.ChannelType), nil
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
	default:
		requestPath := meta.RequestURLPath
		if idx := strings.Index(requestPath, "?"); idx >= 0 {
			requestPath = requestPath[:idx]
		}
		if requestPath == "/v1/messages" {
			if meta.ChannelType == channeltype.OpenAI &&
				!IsModelsOnlySupportedByChatCompletionAPI(meta.ActualModelName) &&
				!fallsBackToChat(meta) {
				responseAPIPath := "/v1/responses"
				return GetFullRequestURL(meta.BaseURL, responseAPIPath, meta.ChannelType), nil
			}
			chatCompletionsPath := "/v1/chat/completions"
			return GetFullRequestURL(meta.BaseURL, chatCompletionsPath, meta.ChannelType), nil
		}

		if meta.ChannelType == channeltype.OpenAI &&
			(meta.Mode == relaymode.ChatCompletions || meta.Mode == relaymode.ClaudeMessages) &&
			!IsModelsOnlySupportedByChatCompletionAPI(meta.ActualModelName) &&
			!fallsBackToChat(meta) {
			responseAPIPath := "/v1/responses"
			return GetFullRequestURL(meta.BaseURL, responseAPIPath, meta.ChannelType), nil
		}

		return GetFullRequestURL(meta.BaseURL, meta.RequestURLPath, meta.ChannelType), nil
	}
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
	if shouldNormalizeToolMessageContentForDeepSeek(metaInfo, request) {
		normalizeClaudeThinkingForDeepSeek(lg, request)
		enforceDeepSeekHistoryContract(lg, request)
		normalizeDeepSeekToolMessageContent(lg, request)
	}

	if rewrites := toolnamesafe.SanitizeRequestToolNames(c, request); rewrites > 0 && lg != nil {
		lg.Debug("sanitized tool/function names for strict upstream validators",
			zap.String("model", request.Model),
			zap.Int("rewritten_count", rewrites),
		)
	}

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

// applyRequestTransformations applies the existing request transformations.
func (a *Adaptor) applyRequestTransformations(meta *meta.Meta, request *model.GeneralOpenAIRequest) error {
	if meta != nil {
		meta.EnsureActualModelName(request.Model)
	}

	switch meta.ChannelType {
	case channeltype.OpenRouter:
		includeReasoning := true
		request.IncludeReasoning = &includeReasoning
		if request.Provider == nil || request.Provider.Sort == "" &&
			config.OpenrouterProviderSort != "" {
			if request.Provider == nil {
				request.Provider = &model.RequestProvider{}
			}

			request.Provider.Sort = config.OpenrouterProviderSort
		}
	default:
	}

	if config.EnforceIncludeUsage && request.Stream {
		if request.StreamOptions == nil {
			request.StreamOptions = &model.StreamOptions{}
		}
		request.StreamOptions.IncludeUsage = true
	}

	if generatesTokens(meta.Mode) {
		if request.MaxTokens != 0 {
			tmpMaxTokens := request.MaxTokens
			request.MaxCompletionTokens = &tmpMaxTokens
			request.MaxTokens = 0
		}

		if request.MaxCompletionTokens == nil || *request.MaxCompletionTokens <= 0 {
			defaultMaxCompletionTokens := request.FallbackMaxTokens()
			request.MaxCompletionTokens = &defaultMaxCompletionTokens
		}
	}

	actualModel := meta.ActualModelName
	if strings.TrimSpace(actualModel) == "" {
		actualModel = request.Model
	}
	channelType := 0
	if meta != nil {
		channelType = meta.ChannelType
	}
	supportsReasoning := isModelSupportedReasoning(actualModel)
	isGemini4Compatible := channelType == channeltype.GeminiOpenAICompatible && geminiOpenaiCompatible.IsGemini4Model(normalizedModelName(actualModel))

	if isGemini4Compatible {
		if err := applyGemini4CompatibleReasoning(actualModel, request); err != nil {
			return errors.Wrap(err, "apply Gemini compatible controls")
		}
	} else if supportsReasoning {
		// Sampling depends on the effective effort, not merely on whether the
		// model is capable of reasoning. Preserve explicit zero values at none.
		request.ReasoningEffort = normalizeReasoningEffortForModel(actualModel, statedReasoningEffort(request))
		if !modelSupportsSampling(actualModel, request.ReasoningEffort) {
			targetsResponseAPI := meta.Mode == relaymode.ResponseAPI ||
				(meta.ChannelType == channeltype.OpenAI && !IsModelsOnlySupportedByChatCompletionAPI(actualModel)) ||
				(meta.ChannelType == channeltype.Azure && azureRequiresResponseAPI(actualModel))

			if targetsResponseAPI {
				request.Temperature = nil
			} else {
				temperature := float64(1)
				request.Temperature = &temperature
			}
			request.TopP = nil
		}

		// Preserve historical Chat-route reasoning semantics, but keep system
		// messages on every Responses-converted route (native OpenAI, Azure and
		// OpenAI-compatible Responses channels): the converter moves the leading
		// system message into the upstream instructions field, which the
		// Responses API accepts for every model it serves. Only the legacy
		// o1-preview/o1-mini snapshots reject system and developer roles.
		if !shouldForceResponseAPI(meta) || legacyReasoningRejectsSystemRole(actualModel) {
			request.Messages = func(raw []model.Message) (filtered []model.Message) {
				for i := range raw {
					if raw[i].Role != "system" {
						filtered = append(filtered, raw[i])
					}
				}

				return
			}(request.Messages)
		}
	} else {
		request.ReasoningEffort = nil
	}

	if isWebSearchModel(actualModel) {
		request.Temperature = nil
		request.TopP = nil
		request.PresencePenalty = nil
		request.N = nil
		request.FrequencyPenalty = nil
	}

	modelName := actualModel
	// Only OpenAI knows this tool. Other Chat providers would refuse it or run a paid
	// search beside the one the caller asked for.
	takesSearchTool := meta.ChannelType == channeltype.OpenAI || meta.ChannelType == channeltype.Azure ||
		meta.Mode == relaymode.ResponseAPI || shouldForceResponseAPI(meta)
	if takesSearchTool && (isDeepResearchModel(modelName) || request.WebSearchOptions != nil) {
		ensureWebSearchTool(request)
	}

	// The Responses conversion maps a forced hosted search itself; as a function
	// choice it would name no function.
	if request.ToolChoice != nil && !(shouldForceResponseAPI(meta) && choosesHostedSearch(request.ToolChoice)) {
		// OpenAI and Azure serve some models through Chat, which needs its own form.
		if shouldForceResponseAPI(meta) || (meta != nil && meta.Mode == relaymode.ResponseAPI) {
			request.ToolChoice, _ = NormalizeToolChoiceForResponse(request.ToolChoice)
		} else if nested, ok := chatToolChoice(request.ToolChoice); ok {
			request.ToolChoice = nested
		} else {
			request.ToolChoice, _ = NormalizeToolChoice(request.ToolChoice)
		}
	}

	// Lossless native-schema provenance follows the actual schema through MCP
	// retries and shallow copies. Ordinary formats retain the legacy policy.
	preserveGemini4OutputSchema := isGemini4Compatible && request.ResponseFormat != nil &&
		request.ResponseFormat.JsonSchema.PreservesNativeConstraintsFor(channelType)
	if !preserveGemini4OutputSchema && request.ResponseFormat != nil && request.ResponseFormat.JsonSchema != nil && request.ResponseFormat.JsonSchema.Schema != nil {
		if normalized, changed := NormalizeStructuredJSONSchemaForModel(request.ResponseFormat.JsonSchema.Schema, channelType, actualModel); changed {
			request.ResponseFormat.JsonSchema.Schema = normalized
		}
	}

	if len(request.Functions) > 0 {
		for idx := range request.Functions {
			if params, ok := request.Functions[idx].Parameters.(map[string]any); ok && params != nil {
				if normalized, changed := NormalizeStructuredJSONSchemaForModel(params, channelType, actualModel); changed {
					request.Functions[idx].Parameters = normalized
				}
			}
		}
	}

	if len(request.Tools) > 0 {
		for idx := range request.Tools {
			if fn := request.Tools[idx].Function; fn != nil {
				if paramMap, ok := fn.Parameters.(map[string]any); ok && paramMap != nil {
					if normalized, changed := NormalizeStructuredJSONSchemaForModel(paramMap, channelType, actualModel); changed {
						fn.Parameters = normalized
					}
				}
			}
		}
	}

	if request.Stream && !config.EnforceIncludeUsage && strings.HasSuffix(request.Model, "-audio") {
		return errors.New("set ENFORCE_INCLUDE_USAGE=true to enable stream mode for gpt-4o-audio")
	}

	for i := range request.Messages {
		parts := request.Messages[i].ParseContent()
		if len(parts) == 0 {
			continue
		}
		changed := false
		for pi := range parts {
			if parts[pi].Type == model.ContentTypeImageURL && parts[pi].ImageURL != nil {
				url := parts[pi].ImageURL.Url
				if url != "" && !strings.HasPrefix(url, "data:image/") {
					if dataURL, err := toDataURL(url); err == nil && dataURL != "" {
						parts[pi].ImageURL.Url = dataURL
						changed = true
					}
				}
				if parts[pi].ImageURL.Url != "" && strings.HasPrefix(parts[pi].ImageURL.Url, "data:image/") {
					if err := image.ValidateDataURLImage(parts[pi].ImageURL.Url); err != nil {
						return errors.Wrap(err, "validate inline image data")
					}
				}
			}
		}
		if changed {
			request.Messages[i].Content = parts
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

	converted, err := openai_compatible.ConvertClaudeRequest(c, request)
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
	if shouldNormalizeToolMessageContentForDeepSeek(metaInfo, openaiRequest) {
		normalizeClaudeThinkingForDeepSeek(gmw.GetLogger(c), openaiRequest)
		enforceDeepSeekHistoryContract(gmw.GetLogger(c), openaiRequest)
		normalizeDeepSeekToolMessageContent(gmw.GetLogger(c), openaiRequest)
	}
	if rewrites := toolnamesafe.SanitizeRequestToolNames(c, openaiRequest); rewrites > 0 {
		if lg := gmw.GetLogger(c); lg != nil {
			lg.Debug("sanitized tool/function names for strict upstream validators",
				zap.String("model", openaiRequest.Model),
				zap.Int("rewritten_count", rewrites),
			)
		}
	}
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
