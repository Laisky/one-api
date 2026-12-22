package controller

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/state"
)

// getChannelRatios gets channel model and completion ratios from unified ModelConfigs
func getChannelRatios(c *gin.Context) (map[string]float64, map[string]float64) {
	channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)

	// Only use unified ModelConfigs after migration
	ctx := gmw.Ctx(c)
	modelRatios := channel.GetModelRatioFromConfigsWithContext(ctx)
	completionRatios := channel.GetCompletionRatioFromConfigsWithContext(ctx)

	return modelRatios, completionRatios
}

func getChannelModelConfigs(c *gin.Context) map[string]model.ModelConfigLocal {
	channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
	return channel.GetModelPriceConfigsWithContext(gmw.Ctx(c))
}

// errStateSelectorsMutuallyExclusive marks the dual-selector validation failure
// (both conversation and previous_response_id supplied) so RelayResponseAPIHelper
// can map it to the stable invalid_state_selector code (Section 6, E01). Its
// message is preserved so message-based assertions keep working.
var errStateSelectorsMutuallyExclusive = errors.New("conversation and previous_response_id are mutually exclusive")

// getAndValidateResponseAPIRequest gets and validates Response API request
func getAndValidateResponseAPIRequest(c *gin.Context) (*openai.ResponseAPIRequest, error) {
	// Background execution has no durable terminal settlement (#483). The typed
	// field alone is not enough: case-insensitive struct decoding lets a later
	// "Background":false hide an earlier "background":true that a provider would
	// honor, and non-JSON content types bind the typed request from elsewhere.
	// Inspect every raw root key, independent of how the typed request is bound.
	rawBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "get raw Response API request body")
	}
	if err := openai.ValidateResponseBackgroundPayload(rawBody); err != nil {
		return nil, err
	}

	responseAPIRequest := &openai.ResponseAPIRequest{}
	if err := common.UnmarshalBodyReusable(c, responseAPIRequest); err != nil {
		return nil, errors.Wrap(err, "unmarshal Response API request")
	}
	if responseAPIRequest.MaxOutputTokens != nil && *responseAPIRequest.MaxOutputTokens < 0 {
		return nil, errors.New("max_output_tokens must not be negative")
	}
	if responseAPIRequest.MaxToolCalls != nil && *responseAPIRequest.MaxToolCalls < 0 {
		return nil, errors.New("max_tool_calls must not be negative")
	}
	if responseAPIRequest.Background != nil && *responseAPIRequest.Background {
		return nil, errors.WithStack(openai.ErrResponseBackgroundUnsupported)
	}

	// Basic validation
	if responseAPIRequest.Model == "" {
		return nil, errors.New("model is required")
	}

	hasInput := len(responseAPIRequest.Input) > 0
	hasPrompt := responseAPIRequest.Prompt != nil
	if hasInput && hasPrompt {
		return nil, errors.New("input and prompt are mutually exclusive - provide only one")
	}

	if state.Enabled() {
		// With the gateway state layer active, a state selector can supply the
		// prior context, so input/prompt becomes optional (A03/B09). The two
		// selectors are mutually exclusive per the Responses contract (R3/B08).
		hasPrev := responseAPIRequest.PreviousResponseId != nil &&
			strings.TrimSpace(*responseAPIRequest.PreviousResponseId) != ""
		hasConv := responseAPIRequest.Conversation.ConversationID() != ""
		if hasPrev && hasConv {
			// Surface a sentinel so the caller returns the documented
			// invalid_state_selector error code rather than the generic
			// invalid_response_api_request (Section 6, rows A01/E01).
			return nil, errors.WithStack(errStateSelectorsMutuallyExclusive)
		}
		if !hasInput && !hasPrompt && !hasPrev && !hasConv {
			return nil, errors.New("either input, prompt, or a state selector is required")
		}
		return responseAPIRequest, nil
	}

	// Feature disabled: preserve current behavior exactly (row O01).
	if !hasInput && !hasPrompt {
		return nil, errors.New("either input or prompt is required")
	}

	return responseAPIRequest, nil
}

// getResponseAPIPromptTokens estimates prompt tokens for Response API requests:
// instructions, input items, the prompt template reference, and the tool and
// text-format schemas that providers bill as input and cache with the prefix.
// Parameters: ctx carries the request logger and responseAPIRequest is the
// request (it is not modified). It returns the estimate, at least 10 tokens.
func getResponseAPIPromptTokens(ctx context.Context, responseAPIRequest *openai.ResponseAPIRequest) int {
	if responseAPIRequest == nil {
		return 0
	}
	totalTokens := 0
	totalTokens += countResponseAPIInstructionsTokens(ctx, responseAPIRequest)
	totalTokens += countResponseAPIInputTokens(ctx, responseAPIRequest.Input, responseAPIRequest.Model)
	if responseAPIRequest.Prompt != nil {
		totalTokens += countResponseAPIPromptTemplateTokens(ctx, responseAPIRequest.Prompt, responseAPIRequest.Model)
	}
	totalTokens += responseToolsPromptTokens(responseAPIRequest.Tools, responseAPIRequest.Model)
	totalTokens += promptJSONTokens(responseAPIRequest.Text, responseAPIRequest.Model)

	if totalTokens < 10 {
		totalTokens = 10
	}
	return totalTokens
}

// countResponseAPIInstructionsTokens counts tokens in the instructions field.
// Parameters: ctx is the request context; request is the Response API request.
// Returns: the token count for instructions, or 0 if absent.
func countResponseAPIInstructionsTokens(ctx context.Context, request *openai.ResponseAPIRequest) int {
	if request == nil || request.Instructions == nil || strings.TrimSpace(*request.Instructions) == "" {
		return 0
	}
	return openai.CountTokenText(*request.Instructions, request.Model)
}

// countResponseAPIPromptTemplateTokens counts tokens for prompt templates and variables.
// Parameters: ctx is the request context; prompt is the prompt template; model is the target model name.
// Returns: the estimated token count for the prompt template.
func countResponseAPIPromptTemplateTokens(ctx context.Context, prompt *openai.ResponseAPIPrompt, model string) int {
	if prompt == nil {
		return 0
	}
	total := 0
	if prompt.Id != "" {
		total += openai.CountTokenText(prompt.Id, model)
	}
	for _, value := range prompt.Variables {
		total += countResponseAPIValueTokens(ctx, value, model)
	}
	return total
}

// countResponseAPIInputTokens counts tokens for Response API input items.
// Parameters: ctx is the request context; input is the Response API input list; model is the target model name.
// Returns: the estimated token count for the input payload.
func countResponseAPIInputTokens(ctx context.Context, input openai.ResponseAPIInput, model string) int {
	total := 0
	for _, item := range input {
		total += countResponseAPIInputItemTokens(ctx, item, model)
	}
	return total
}

// countResponseAPIInputItemTokens counts tokens for a single Response API input item.
// Parameters: ctx is the request context; item is the input element; model is the target model name.
// Returns: the estimated token count for the item.
func countResponseAPIInputItemTokens(ctx context.Context, item any, model string) int {
	switch v := item.(type) {
	case string:
		return openai.CountTokenText(v, model)
	case map[string]any:
		return countResponseAPIInputMapTokens(ctx, v, model)
	default:
		return countResponseAPIValueTokens(ctx, v, model)
	}
}

// countResponseAPIInputMapTokens counts tokens for map-shaped Response API input items.
// Parameters: ctx is the request context; itemMap is the input object; model is the target model name.
// Returns: the estimated token count for the input object.
func countResponseAPIInputMapTokens(ctx context.Context, itemMap map[string]any, model string) int {
	total := 0
	role, _ := itemMap["role"].(string)
	name, _ := itemMap["name"].(string)
	if role != "" {
		tokensPerMessage, tokensPerName := responseMessageTokenOverhead(model)
		total += tokensPerMessage
		total += openai.CountTokenText(role, model)
		if name != "" {
			total += tokensPerName
			total += openai.CountTokenText(name, model)
		}
	}

	if typeVal, ok := itemMap["type"].(string); ok {
		switch strings.ToLower(typeVal) {
		case "function_call":
			if nameVal, ok := itemMap["name"].(string); ok && nameVal != "" {
				total += openai.CountTokenText(nameVal, model)
			}
			if args, ok := itemMap["arguments"]; ok {
				total += countResponseAPIValueTokens(ctx, args, model)
			}
			return total
		case "function_call_output", "custom_tool_call_output":
			if output, ok := itemMap["output"]; ok {
				total += countResponseAPIEmbeddedContentTokens(ctx, output, model)
			} else if content, ok := itemMap["content"]; ok {
				total += countResponseAPIEmbeddedContentTokens(ctx, content, model)
			}
			return total
		case "video_read_call_output":
			if media, ok := openai.EstimateVideoReadTokens(itemMap["output"], func(url string) int {
				return openai.EstimateImageTokens(ctx, url, "", model)
			}); ok {
				return total + media
			}
		}
	}

	if content, ok := itemMap["content"]; ok {
		total += countResponseAPIContentTokens(ctx, content, model)
		return total
	}

	if typeVal, ok := itemMap["type"].(string); ok {
		partTokens := countResponseAPIContentPartTokens(ctx, itemMap, typeVal, model)
		if partTokens > 0 {
			total += partTokens
			return total
		}
	}

	total += countResponseAPIValueTokens(ctx, itemMap, model)
	return total
}

// countResponseAPIEmbeddedContentTokens counts tool-output values while
// recognizing nested Responses content parts such as file-backed images.
// Parameters: ctx is the request context; value is the tool output; model is the target model name.
// Returns: the estimated token count for text and structured content in value.
func countResponseAPIEmbeddedContentTokens(ctx context.Context, value any, model string) int {
	switch v := value.(type) {
	case []any:
		return countResponseAPIContentTokens(ctx, v, model)
	case map[string]any:
		if content, ok := v["content"]; ok {
			return countResponseAPIEmbeddedContentTokens(ctx, content, model)
		}
		if typeStr, ok := v["type"].(string); ok {
			return countResponseAPIContentPartTokens(ctx, v, typeStr, model)
		}
	}
	return countResponseAPIValueTokens(ctx, value, model)
}

// countResponseAPIContentTokens counts tokens for a Response API content field.
// Parameters: ctx is the request context; content is the content payload; model is the target model name.
// Returns: the estimated token count for the content payload.
func countResponseAPIContentTokens(ctx context.Context, content any, model string) int {
	switch v := content.(type) {
	case string:
		return openai.CountTokenText(v, model)
	case []any:
		total := 0
		for _, raw := range v {
			if partMap, ok := raw.(map[string]any); ok {
				typeStr, _ := partMap["type"].(string)
				total += countResponseAPIContentPartTokens(ctx, partMap, typeStr, model)
				continue
			}
			total += countResponseAPIValueTokens(ctx, raw, model)
		}
		return total
	default:
		return countResponseAPIValueTokens(ctx, v, model)
	}
}

// countResponseAPIContentPartTokens counts tokens for a single content part item.
// Parameters: ctx is the request context; partMap is the content part map; partType is the declared type; model is the target model name.
// Returns: the estimated token count for the content part.
func countResponseAPIContentPartTokens(ctx context.Context, partMap map[string]any, partType string, model string) int {
	typeStr := strings.ToLower(strings.TrimSpace(partType))
	switch typeStr {
	case "input_text", "output_text":
		if text, ok := partMap["text"].(string); ok && text != "" {
			return openai.CountTokenText(text, model)
		}
	case "input_image":
		url, _ := partMap["image_url"].(string)
		detail, _ := partMap["detail"].(string)
		if strings.TrimSpace(url) == "" {
			fileID, _ := partMap["file_id"].(string)
			fileData, _ := partMap["file_data"].(string)
			if strings.TrimSpace(fileID) == "" && strings.TrimSpace(fileData) == "" {
				return 0
			}
			// The provider resolves file-backed images that the gateway cannot
			// inspect; they still receive a conservative image allowance.
			url = ""
		}
		return openai.EstimateImageTokens(ctx, url, detail, model)
	case "input_audio":
		if partMap["audio_url"] != nil || partMap["file_id"] != nil {
			return openai.EstimateResponseAudioTokens(partMap)
		}
		if inputAudio, ok := partMap["input_audio"].(map[string]any); ok {
			if data, ok := inputAudio["data"].(string); ok && data != "" {
				return countResponseAPIAudioTokens(ctx, data, model)
			}
		}
	}
	if text, ok := partMap["text"].(string); ok && text != "" {
		return openai.CountTokenText(text, model)
	}
	return countResponseAPIValueTokens(ctx, partMap, model)
}

// countResponseAPIAudioTokens counts tokens for base64 audio inputs.
// Parameters: ctx is the request context; base64Data is the audio payload; model is the target model name.
// Returns: the estimated token count for the audio input.
func countResponseAPIAudioTokens(ctx context.Context, base64Data string, model string) int {
	lg := gmw.GetLogger(ctx)
	tokens, err := openai.CountInputAudioTokens(ctx, base64Data, model)
	if err != nil {
		if lg != nil {
			lg.Debug("response api audio token count failed",
				zap.Error(err),
				zap.String("model", model),
			)
		}
		return 0
	}
	return tokens
}

// countResponseAPIValueTokens counts tokens for arbitrary values by serializing to JSON when needed.
// Parameters: ctx is the request context; value is the payload; model is the target model name.
// Returns: the estimated token count for the value.
func countResponseAPIValueTokens(ctx context.Context, value any, model string) int {
	lg := gmw.GetLogger(ctx)
	switch v := value.(type) {
	case string:
		return openai.CountTokenText(v, model)
	case nil:
		return 0
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			if lg != nil {
				lg.Debug("response api value token count fallback",
					zap.Error(err),
					zap.String("model", model),
				)
			}
			return 0
		}
		return openai.CountTokenText(string(raw), model)
	}
}

// responseMessageTokenOverhead returns per-message overhead values for chat-like inputs.
// Parameters: model is the target model name.
// Returns: tokensPerMessage and tokensPerName to approximate chat-style overhead.
func responseMessageTokenOverhead(model string) (int, int) {
	if model == "gpt-3.5-turbo-0301" {
		return 4, -1
	}
	return 3, 1
}

// sanitizeResponseAPIRequest sanitizes Response API request by removing parameters not supported by reasoning models
func sanitizeResponseAPIRequest(request *openai.ResponseAPIRequest, channelType int, actualModel ...string) {
	if request == nil {
		return
	}
	modelName := strings.TrimSpace(strings.ToLower(request.Model))
	schemaModel := modelName
	if len(actualModel) > 0 && strings.TrimSpace(actualModel[0]) != "" {
		schemaModel = actualModel[0]
	}

	if isReasoningModel(modelName) {
		request.Temperature = nil
		request.TopP = nil
	}

	if request.Text != nil && request.Text.Format != nil && request.Text.Format.Schema != nil {
		if normalized, changed := openai.NormalizeStructuredJSONSchemaForModel(request.Text.Format.Schema, channelType, schemaModel); changed {
			request.Text.Format.Schema = normalized
		}
	}

	for idx := range request.Tools {
		tool := &request.Tools[idx]
		toolType := strings.ToLower(strings.TrimSpace(tool.Type))
		if (toolType == "web_search_preview" || toolType == "web_search_preview_reasoning" || toolType == "web_search_preview_non_reasoning") && channelType != channeltype.OpenAI {
			tool.Type = "web_search"
		}
		if tool.Parameters != nil {
			tool.Parameters, _ = openai.NormalizeStructuredJSONSchemaForModel(tool.Parameters, channelType, schemaModel)
		}
		if tool.Function != nil {
			if params, ok := tool.Function.Parameters.(map[string]any); ok && params != nil {
				if normalized, changed := openai.NormalizeStructuredJSONSchemaForModel(params, channelType, schemaModel); changed {
					tool.Function.Parameters = normalized
				}
			}
		}
	}
}

// sanitizeChatCompletionRequest sanitizes Chat Completion request by removing parameters not supported by reasoning models
func sanitizeChatCompletionRequest(request *relaymodel.GeneralOpenAIRequest) {
	if request == nil {
		return
	}
	modelName := strings.TrimSpace(strings.ToLower(request.Model))

	if isReasoningModel(modelName) {
		request.Temperature = nil
		request.TopP = nil
	}
}

// supportsNativeResponseAPI checks if the channel supports Response API natively
func supportsNativeResponseAPI(meta *metalib.Meta) bool {
	if meta == nil {
		return false
	}

	modelName := strings.TrimSpace(strings.ToLower(meta.ActualModelName))
	if modelName == "" {
		modelName = strings.TrimSpace(strings.ToLower(meta.OriginModelName))
	}
	if modelName != "" && openai.IsModelsOnlySupportedByChatCompletionAPI(modelName) {
		return false
	}

	if hasDeepSeekModel(meta) && isDeepSeekUpstream(meta) {
		return supportsDeepSeekNativeResponseAPI(meta)
	}

	switch meta.ChannelType {
	case channeltype.OpenAI:
		base := strings.TrimSpace(strings.ToLower(meta.BaseURL))
		if base == "" {
			return true
		}
		return strings.Contains(base, "api.openai.com")
	case channeltype.Azure:
		return openai.AzureRequiresResponseAPI(meta.ActualModelName)
	case channeltype.XAI:
		// XAI supports Response API natively
		return true
	case channeltype.OpenAICompatible:
		return channeltype.UseOpenAICompatibleResponseAPI(meta.Config.APIFormat)
	default:
		return false
	}
}

// supportsDeepSeekNativeResponseAPI reports whether the request targets a model
// served by DeepSeek's native, stateless Responses endpoint. DeepSeek exposes
// that endpoint for the current Flash and Pro API names and Flash aliases.
func supportsDeepSeekNativeResponseAPI(meta *metalib.Meta) bool {
	if meta == nil || !isDeepSeekUpstream(meta) {
		return false
	}

	modelName := strings.TrimSpace(strings.ToLower(meta.ActualModelName))
	if modelName == "" {
		modelName = strings.TrimSpace(strings.ToLower(meta.OriginModelName))
	}

	// https://api-docs.deepseek.com/guides/responses_api/
	return deepseekcompat.IsFlashVisionModel(modelName) || modelName == "deepseek-v4-pro"
}

// isDeepSeekModel checks if the model is a DeepSeek model
func isDeepSeekModel(modelName string) bool {
	return deepseekcompat.IsDeepSeekModel(modelName)
}

// isDeepSeekUpstream reports whether the channel uses DeepSeek's own API
// contract, as opposed to a third-party host (NVIDIA, Novita, SiliconFlow,
// Together, ...) that merely serves DeepSeek open-weight checkpoints.
//
// DeepSeek-specific request handling (structured-output downgrade,
// reasoning_effort stripping) and adaptor/pricing selection are properties of
// DeepSeek's API contract, not of the model weights.
func isDeepSeekUpstream(meta *metalib.Meta) bool {
	return deepseekcompat.UsesDeepSeekAPIContract(meta)
}

// hasDeepSeekModel reports whether the request model belongs to the DeepSeek family.
func hasDeepSeekModel(meta *metalib.Meta) bool {
	if meta == nil {
		return false
	}
	return isDeepSeekModel(meta.ActualModelName) || isDeepSeekModel(meta.OriginModelName)
}

// shouldRouteResponseFallbackThroughDeepSeek reports whether a Response API ->
// Chat Completion fallback request must be handled by the DeepSeek adaptor so
// DeepSeek's request-conversion quirks apply. This is true only when the model
// is a DeepSeek model AND the channel's upstream is actually DeepSeek's API.
//
// Overriding meta.APIType drives BOTH request routing and pricing
// (resolvePricingAdaptor keys off meta.APIType), so a model-name match alone
// would mis-route and mis-bill third-party hosts — e.g. NVIDIA's free
// deepseek-ai/* models would be billed at the default rate instead of free.
func shouldRouteResponseFallbackThroughDeepSeek(meta *metalib.Meta) bool {
	if meta == nil {
		return false
	}
	if !hasDeepSeekModel(meta) {
		return false
	}
	return isDeepSeekUpstream(meta)
}

// isReasoningModel identifies models requiring OpenAI-style sampling removal.
// DeepSeek accepts top_p in thinking mode and temperature in non-thinking mode,
// so its canonical names and aliases must leave sampling controls to upstream.
func isReasoningModel(modelName string) bool {
	if modelName == "" {
		return false
	}
	// Check for reasoning model prefixes (direct model names)
	if strings.HasPrefix(modelName, "gpt-5") ||
		strings.HasPrefix(modelName, "o1") ||
		strings.HasPrefix(modelName, "o3") ||
		strings.HasPrefix(modelName, "o4") ||
		strings.HasPrefix(modelName, "o-") {
		return true
	}
	// Also check for prefixed model names (e.g., "azure-gpt-5-nano", "vertex-o1-mini")
	// These are user-facing aliases that map to reasoning models.
	return strings.Contains(modelName, "-gpt-5") ||
		strings.Contains(modelName, "-o1-") ||
		strings.Contains(modelName, "-o3-") ||
		strings.Contains(modelName, "-o4-") ||
		strings.HasSuffix(modelName, "-o1") ||
		strings.HasSuffix(modelName, "-o3") ||
		strings.HasSuffix(modelName, "-o4")
}

// applyResponseAPIStreamParams applies stream parameters from query to meta
func applyResponseAPIStreamParams(c *gin.Context, meta *metalib.Meta) error {
	streamParam := c.Query("stream")
	if streamParam == "" {
		meta.IsStream = false
		return nil
	}

	stream, err := strconv.ParseBool(streamParam)
	if err != nil {
		return errors.Wrap(err, "parse stream query parameter")
	}
	meta.IsStream = stream
	return nil
}
