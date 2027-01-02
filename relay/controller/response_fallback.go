package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/apitype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/tooling"
)

// relayResponseAPIThroughChat routes Response API requests through the Chat Completion fallback
func relayResponseAPIThroughChat(c *gin.Context, meta *metalib.Meta, responseAPIRequest *openai.ResponseAPIRequest) *relaymodel.ErrorWithStatusCode {
	if adaptor.IsXAIResponsesOnlyModel(meta) {
		return openai.ErrorWrapper(errors.Wrap(adaptor.ErrModelRequiresResponsesTransport,
			"this request requires a Chat fallback that Grok 5 Beta does not support"),
			"unsupported_model_transport", http.StatusBadRequest)
	}
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)

	// Bound input before the pending snapshot and again after hydration, even
	// when persistence is disabled, before any fallback normalization/conversion.
	responseAPIRequest, toolCatalog, stateErr := prepareResponseFallbackInput(ctx, c, meta, responseAPIRequest)
	if stateErr != nil {
		return stateErr
	}
	// Only the fallback copy is canonicalized. Preserve native Responses
	// spellings and the persisted request across retries on other channels.
	if heliumHostedSearchUnsupported(meta) {
		for i, tool := range responseAPIRequest.Tools {
			switch strings.ToLower(strings.TrimSpace(tool.Type)) {
			case "web_search_2025_08_26", "web_search_preview_2025_03_11":
				responseAPIRequest.Tools[i].Type = tooling.BuiltinWebSearch
			}
		}
	}
	// Conversion and both renderers share the catalog admission validated.
	c.Set(ctxkey.ResponseFallbackToolCatalog, toolCatalog)

	inputStats, inputChanged := openai.NormalizeResponseAPIInputContentTypes(&responseAPIRequest.Input)
	dataURLStats, dataURLChanged := openai.NormalizeResponseAPIInputEmbeddedImageDataURLs(&responseAPIRequest.Input)
	if config.DebugEnabled && (inputChanged || dataURLChanged) {
		lg.Debug("normalized Response API input for chat fallback",
			zap.Int("assistant_input_text_fixed", inputStats.AssistantInputTextFixed),
			zap.Int("non_assistant_output_text_fixed", inputStats.NonAssistantOutputTextFixed),
			zap.Int("embedded_image_dataurl_redacted", dataURLStats.DataURLRedacted),
			zap.Int("embedded_image_dataurl_redacted_bytes", dataURLStats.DataURLRedactedBytes),
		)
	}

	callerChoice := responseAPIRequest.ToolChoice
	chatRequest, responseTools, refusal := lowerResponseToChat(meta, responseAPIRequest, toolCatalog)
	if refusal != nil {
		return refusal
	}
	downstreamStream := chatRequest.Stream

	meta.Mode = relaymode.ChatCompletions
	meta.IsStream = chatRequest.Stream
	sanitizeChatCompletionRequest(chatRequest)
	meta.OriginModelName = chatRequest.Model
	chatRequest.Model = metalib.GetMappedModelName(meta.OriginModelName, meta.ModelMapping)
	meta.ActualModelName = chatRequest.Model
	// Route through the DeepSeek adaptor ONLY when the channel's upstream is
	// actually DeepSeek's API. This override changes both the request adaptor
	// and the pricing adaptor, so scoping it to real DeepSeek upstreams keeps
	// third-party hosts of DeepSeek open weights (NVIDIA, Novita, SiliconFlow,
	// ...) on their own adaptor and pricing. See
	// shouldRouteResponseFallbackThroughDeepSeek for the rationale.
	if shouldRouteResponseFallbackThroughDeepSeek(meta) {
		meta.APIType = apitype.DeepSeek
	}
	// Gateway Claude thinking blocks reach only the Claude converter; strip them
	// once the upstream is final so no other Chat upstream receives them.
	applyClaudeThinkingReplayPolicy(c, meta, responseAPIRequest.Input, chatRequest)
	applyThinkingQueryToChatRequest(c, chatRequest, meta)
	meta.RequestURLPath = "/v1/chat/completions"
	meta.ResponseAPIFallback = true
	meta.NativeResponsesUpstream = supportsNativeResponseAPI(meta)
	if c.Request != nil && c.Request.URL != nil {
		c.Request.URL.Path = "/v1/chat/completions"
		c.Request.URL.RawPath = "/v1/chat/completions"
	}
	metalib.Set2Context(c, meta)
	if tariffErr := validateNativeNanoImageTariff(c, meta); tariffErr != nil {
		return tariffErr
	}
	if choiceErr := planAttemptFields(c, meta); choiceErr != nil {
		return choiceErr
	}

	channel, requestAdaptor := attemptChannel(c), relay.GetAdaptor(meta.APIType)
	if requestAdaptor == nil {
		return openai.ErrorWrapper(errors.New("invalid api type"), "invalid_api_type", http.StatusBadRequest)
	}

	registry, mcpToolNames, regErr := expandMCPBuiltinsInChatRequest(c, meta, channel, requestAdaptor, chatRequest)
	if regErr != nil {
		return openai.ErrorWrapper(regErr, "mcp_tool_registry_failed", http.StatusBadRequest)
	}
	if registry == nil {
		chatRequest.Tools = chatRequest.Tools[:len(chatRequest.Tools)-responseTools]
	} else {
		registry.limits.limitTotal(responseAPIRequest.MaxToolCalls)
		if prunedTools := pruneResponseOnlyToolsAfterMCPExpansion(chatRequest); len(prunedTools) > 0 {
			lg.Debug("pruned response-only tools after mcp expansion", zap.Strings("tools", prunedTools))
		}
		chatRequest.ToolChoice = normalizeChatToolChoiceForMCP(chatRequest.ToolChoice, mcpToolNames)
		if chatRequest.Stream {
			lg.Debug("mcp tool execution uses non-streaming upstream rounds")
			chatRequest.Stream, chatRequest.StreamOptions = false, nil
			meta.IsStream = false
		}
	}

	if chosen, ok := chosenDeclaredTool(callerChoice, chatRequest.Tools, registry); ok {
		chatRequest.ToolChoice = chosen
	}

	origWriter := c.Writer
	var capture *responseCaptureWriter
	if !meta.IsStream {
		capture = newResponseCaptureWriter(origWriter)
		c.Writer = capture
		defer func() {
			c.Writer = origWriter
		}()
	}

	c.Set(ctxkey.ResponseAPIRequestOriginal, responseAPIRequest)
	if chatRequest.Stream {
		c.Set(ctxkey.ResponseStreamRewriteHandler, newChatToResponseStreamBridge(c, meta, responseAPIRequest))
	} else {
		c.Set(ctxkey.ResponseRewriteHandler, func(gc *gin.Context, status int, textResp *openai_compatible.SlimTextResponse) error {
			previous := gc.Writer
			gc.Writer = origWriter
			defer func() { gc.Writer = previous }()
			return renderChatResponseAsResponseAPI(gc, status, textResp, responseAPIRequest, meta)
		})
	}

	// Include original Responses tool declarations that Chat conversion omits.
	responseToolRequests := tooling.CollectResponseBuiltins(responseAPIRequest)
	for name := range mcpToolNames {
		delete(responseToolRequests, name)
	}
	_, responseRequestedSearch := responseToolRequests["web_search"]
	if err := applyGoogleChatAdmission(meta, chatRequest, responseRequestedSearch); err != nil {
		return wrapConvertRequestError(err)
	}
	addResponseGoogleTools(c, meta, responseAPIRequest, chatRequest, mcpToolNames, responseToolRequests)
	if err := tooling.ValidateResponseBuiltinToolsWithExclusions(responseAPIRequest, meta, channel, requestAdaptor, mcpToolNames); err != nil {
		return openai.ErrorWrapper(err, builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	if len(responseToolRequests) > 0 {
		quotes, quoteErr := tooling.BuiltinToolQuotes(gmw.Ctx(c), responseAPIRequest.Model, meta, channel, requestAdaptor, responseToolRequests)
		if quoteErr != nil {
			return openai.ErrorWrapper(quoteErr, builtinToolAdmissionErrorCode(quoteErr), http.StatusBadRequest)
		}
		tooling.RecordConservativeDeepSeekTools(c, meta, quotes, nil)
	}
	if err := tooling.ValidateChatBuiltinTools(c, chatRequest, meta, channel, requestAdaptor); err != nil {
		return openai.ErrorWrapper(err, builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	// Forward the admitted hosted web search as a Claude server tool where the
	// platform runs and meters it; its allowance joins the reservation below.
	if searchErr := planResponseFallbackClaudeWebSearch(c, meta, channel, requestAdaptor, responseAPIRequest, chatRequest, registry != nil, mcpToolNames); searchErr != nil {
		return searchErr
	}
	if limitErr := shareClaudeToolCalls(c, meta, chatRequest, responseAPIRequest.MaxToolCalls, registry); limitErr != nil {
		return limitErr
	}
	if toolErr := planChatClaudeTools(c, meta, channel, requestAdaptor, chatRequest, registry != nil); toolErr != nil {
		return toolErr
	}
	if _, _, limited := openai.SelectAllowedTools(callerChoice, nil); limited && len(chatRequest.Tools) == 0 && anthropic.ConvertedWebSearchTool(c) == nil {
		chatRequest.ToolChoice = nil // no allowed tool is left to choose
	}

	// Reserve and settle at the admitted processing tier.
	if err := admitChatServiceTier(c, meta, chatRequest); err != nil {
		return wrapConvertRequestError(err)
	}
	// Refuse an invalid client prompt_cache_options before the reservation;
	// the sanitized value is applied to the serialized provider bytes below.
	if _, _, err := clientPromptCacheControlsFor(c, meta); err != nil {
		return wrapConvertRequestError(err)
	}

	prices, pricingAdaptor := resolveAttemptPrices(c, meta, chatRequest.Model), resolvePricingAdaptor(meta)

	// Native Google estimation caches its converted body for dispatch. Resolve
	// the omitted output limit before that conversion so it matches admission.
	stampDefaultMaxTokens(meta, chatRequest, prices.configs, pricingAdaptor)
	promptUsage, bizErr := estimatePromptUsage(c, meta, chatRequest)
	if bizErr != nil {
		logAdmissionFailure(c, "estimatePromptUsage", bizErr)
		return bizErr
	}
	meta.PromptTokens = promptUsage.PromptTokens
	promptUsage = loweredProcessingUsage(c, meta, chatRequest, promptUsage)
	// Before the reservation, so the hold covers the output ceiling a
	// Claude-lowered request sends when the client set none.
	if limit := responseFallbackClaudeMaxOutput(meta, responseAPIRequest, chatRequest, prices.configs, pricingAdaptor, meta.PromptTokens); limit > 0 {
		chatRequest.MaxTokens = limit
		lg.Debug("response fallback sets the default Claude output limit",
			zap.String("model", meta.ActualModelName),
			zap.Int("max_tokens", limit),
			zap.Int("prompt_tokens", meta.PromptTokens))
	}
	attempt := &chatAttempt{c: c, ctx: ctx, meta: meta, request: chatRequest, adaptor: requestAdaptor, channel: channel, prices: prices,
		promptUsage: promptUsage, clientStream: downstreamStream, label: "response_api_fallback"}
	if bizErr := attempt.reserve(); bizErr != nil {
		return bizErr
	}
	defer billingAuditSafetyNet(c)
	defer attempt.track(attempt.estimate)()
	requestAdaptor.Init(meta)
	if registry != nil {
		c.Set(ctxkey.ResponseRewriteHandler, nil)
		c.Set(ctxkey.ResponseStreamRewriteHandler, nil)
		return attempt.runToolLoop(registry, func(response *openai.TextResponse) *relaymodel.ErrorWithStatusCode {
			c.Writer = origWriter
			render := renderChatResponseAsResponseAPI
			if downstreamStream {
				render = renderChatResponseAsResponseAPIStream
			}
			if err := render(c, http.StatusOK, slimToolLoopResponse(response), responseAPIRequest, meta); err != nil {
				return openai.ErrorWrapper(err, "response_rewrite_failed", http.StatusInternalServerError)
			}
			return nil
		})
	}

	body, reason, refusal := fallbackProviderBody(c, meta, chatRequest, requestAdaptor)
	if refusal != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, attempt.reserved, meta.TokenId, reason)
		return refusal
	}
	usage, respErr, done := attempt.exchange(bytes.NewBuffer(body))
	if done {
		return respErr
	}
	usage, charged, respErr := attempt.finalize(usage, respErr)
	if respErr == nil && capture != nil {
		c.Writer = origWriter
		// Delivery failures do not erase provider work or bypass the final ledger.
		respErr = deliverCapturedResponse(c, meta, responseAPIRequest, capture)
	}
	attempt.settle(usage, charged, respErr, true)
	return respErr
}

// lowerResponseToChat converts a Responses request for a Chat upstream. The tools that a
// Chat request cannot declare follow the converted ones, so that the MCP expansion sees
// them. Parameters: meta is the attempt, request the hydrated request, which keeps the
// caller's tool choice for the answer to state, and catalog its admitted tools. Returns:
// the request, how many tools at its end the expansion must replace, or a client error.
func lowerResponseToChat(meta *metalib.Meta, request *openai.ResponseAPIRequest, catalog *openai.ResponseFallbackToolCatalog) (*relaymodel.GeneralOpenAIRequest, int, *relaymodel.ErrorWithStatusCode) {
	// The conversion rewrites a choice of a hosted tool into one of a function in place.
	callerChoice := request.ToolChoice
	forcesSearch := forcesHostedWebSearch(callerChoice)
	var err error
	if request.ToolChoice, err = copyToolChoice(callerChoice); err != nil {
		return nil, 0, openai.ErrorWrapper(errors.Wrap(err, "copy tool_choice"), "convert_response_api_request_failed", http.StatusBadRequest)
	}
	chatRequest, err := openai.ConvertResponseAPIToChatCompletionRequestWithOptions(request, catalog, responseFallbackConversionOptions(meta))
	request.ToolChoice = callerChoice
	if errors.Is(err, openai.ErrResponseBackgroundUnsupported) {
		return nil, 0, openai.ErrorWrapper(err, "background_not_supported", http.StatusBadRequest)
	}
	if err != nil {
		return nil, 0, openai.ErrorWrapper(err, "convert_response_api_request_failed", http.StatusBadRequest)
	}
	if forcesSearch {
		chatRequest.ToolChoice = map[string]any{"type": tooling.BuiltinWebSearch}
	}
	responseTools := slices.DeleteFunc(responseToolsForMCP(meta, request), func(tool relaymodel.Tool) bool {
		return openai.LowersToTypedTool(tool.Type) // the converted request has it already
	})
	// The conversion applied allowed_tools to the tools that it converts.
	if mode, allowed, ok := openai.SelectAllowedTools(callerChoice, responseTools); ok {
		if responseTools = allowed; len(allowed) > 0 {
			chatRequest.ToolChoice = mode
		}
	}
	chatRequest.Tools = append(chatRequest.Tools, responseTools...)
	return chatRequest, len(responseTools), nil
}

// fallbackProviderBody converts the admitted Chat request for the provider. Parameters: c
// receives the converted request, meta is the attempt, request the Chat request and
// provider converts it. Returns: the payload, or a refusal with the reason under which its
// reservation is returned.
func fallbackProviderBody(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, provider adaptor.Adaptor) (body []byte, reason string, refusal *relaymodel.ErrorWithStatusCode) {
	scopeChatRequestForDestination(c, meta, request)
	typedTools := tooling.CollectTypedTools(request.Tools)
	converted, err := preparedGoogleOrConvertRequest(c, meta, request, provider)
	if err != nil {
		return nil, "convert_request_failed", wrapConvertRequestError(err)
	}
	converted = scopeReplayedReasoning(c, meta, sanitizeConvertedChatFields(converted))
	c.Set(ctxkey.ConvertedRequest, converted)

	const marshalFailed = "marshal_converted_request_failed"
	if body, err = json.Marshal(converted); err != nil {
		return nil, marshalFailed, openai.ErrorWrapper(err, marshalFailed, http.StatusInternalServerError)
	}
	if err := typedTools.Require(body); err != nil {
		return nil, "convert_request_failed", wrapConvertRequestError(err)
	}
	if body, err = applyClientPromptCacheOptions(c, meta, body); err != nil {
		return nil, "prompt_cache_options_refused", wrapConvertRequestError(err)
	}
	if body, err = applyAttemptFields(meta, body); err != nil {
		return nil, marshalFailed, openai.ErrorWrapper(err, marshalFailed, http.StatusInternalServerError)
	}
	recordStatedServiceTier(meta, body)
	return body, "", nil
}

// deliverCapturedResponse sends the buffered answer of an adaptor that wrote to the
// client itself instead of calling the rewrite handler. Parameters: c is the request
// with the client's writer restored, meta and request render a Chat answer as a
// Responses one, and capture holds the answer. Any other body goes out as it is, with
// its own headers. It returns the delivery failure.
func deliverCapturedResponse(c *gin.Context, meta *metalib.Meta, request *openai.ResponseAPIRequest, capture *responseCaptureWriter) *relaymodel.ErrorWithStatusCode {
	if c.GetBool(ctxkey.ResponseRewriteApplied) {
		return nil
	}
	body, status := capture.BodyBytes(), capture.StatusCode()
	if len(body) == 0 && !capture.HeaderWritten() {
		return nil
	}
	var slim openai_compatible.SlimTextResponse
	if json.Unmarshal(body, &slim) == nil && len(slim.Choices) > 0 {
		if err := renderChatResponseAsResponseAPI(c, status, &slim, request, meta); err != nil {
			return openai.ErrorWrapper(err, "response_rewrite_failed", http.StatusInternalServerError)
		}
		return nil
	}
	capture.copyHeadersTo(c.Writer.Header())
	if status > 0 {
		c.Writer.WriteHeader(status)
	}
	if len(body) > 0 {
		if _, err := c.Writer.Write(body); err != nil {
			return openai.ErrorWrapper(err, "write_response_body_failed", http.StatusInternalServerError)
		}
	}
	c.Set(ctxkey.ResponseRewriteApplied, true)
	return nil
}

// slimToolLoopResponse returns the answer of a tool loop in the form the Responses
// renderers read.
func slimToolLoopResponse(response *openai.TextResponse) *openai_compatible.SlimTextResponse {
	slim := &openai_compatible.SlimTextResponse{Choices: make([]openai_compatible.TextResponseChoice, 0, len(response.Choices)), Usage: response.Usage}
	for _, choice := range response.Choices {
		slim.Choices = append(slim.Choices, openai_compatible.TextResponseChoice{Index: choice.Index, Message: choice.Message, FinishReason: choice.FinishReason})
	}
	return slim
}

// pruneResponseOnlyToolsAfterMCPExpansion removes Response API tool definitions that could not be represented as chat function tools after MCP alias expansion.
func pruneResponseOnlyToolsAfterMCPExpansion(request *relaymodel.GeneralOpenAIRequest) []string {
	if request == nil || len(request.Tools) == 0 {
		return nil
	}

	pruned := make([]string, 0)
	kept := make([]relaymodel.Tool, 0, len(request.Tools))
	for _, tool := range request.Tools {
		if tool.Function != nil || openai.LowersToTypedTool(tool.Type) {
			kept = append(kept, tool)
			continue
		}

		toolType := strings.TrimSpace(tool.Type)
		if toolType == "" {
			toolType = "<empty>"
		}
		pruned = append(pruned, toolType)
	}

	if len(pruned) == 0 {
		return nil
	}
	request.Tools = kept
	return pruned
}
