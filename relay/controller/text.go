package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/render"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/common/structuredjson"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// RelayTextHelper validates, dispatches, and bills a text or embeddings request.
// It returns an API error for request, upstream, or response failures; response
// errors with usage still proceed to final settlement.
func RelayTextHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	meta := metalib.GetByContext(c)
	if err := logClientRequestPayload(c, "chat_completions"); err != nil {
		return openai.ErrorWrapper(err, "invalid_text_request", http.StatusBadRequest)
	}

	textRequest, err := getAndValidateTextRequest(c, meta.Mode)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_text_request", http.StatusBadRequest)
	}
	meta.IsStream = textRequest.Stream
	c.Set(ctxkey.ChatStreamUsageRequested, textRequest.Stream && textRequest.StreamOptions != nil && textRequest.StreamOptions.IncludeUsage)
	c.Set(ctxkey.ChatStreamUsageHidden, false)

	meta.OriginModelName = textRequest.Model
	textRequest.Model = meta.ActualModelName
	if tariffErr := validateNativeNanoImageTariff(c, meta); tariffErr != nil {
		return tariffErr
	}
	if tariffErr := validateOutputMediaTariff(c, meta, textRequest.Modalities); tariffErr != nil {
		return tariffErr
	}
	applyThinkingQueryToChatRequest(c, textRequest, meta)
	if choiceErr := planAttemptFields(c, meta); choiceErr != nil {
		return choiceErr
	}
	systemPromptReset := setSystemPrompt(gmw.Ctx(c), textRequest, meta.ForcedSystemPrompt)

	channel, requestAdaptor := attemptChannel(c), relay.GetAdaptor(meta.APIType)
	if requestAdaptor == nil {
		return openai.ErrorWrapper(errors.Errorf("invalid api type: %d", meta.APIType), "invalid_api_type", http.StatusBadRequest)
	}

	if responseFallbackLowersToClaude(meta) {
		openai.ApplyAllowedTools(textRequest)
	}
	registry, mcpToolNames, regErr := expandMCPBuiltinsInChatRequest(c, meta, channel, requestAdaptor, textRequest)
	if regErr != nil {
		return openai.ErrorWrapper(regErr, "mcp_tool_registry_failed", http.StatusBadRequest)
	}
	if chosen, ok := chosenDeclaredTool(textRequest.ToolChoice, textRequest.Tools, registry); ok {
		textRequest.ToolChoice = chosen
	}
	clientStream := textRequest.Stream
	if registry != nil {
		textRequest.ToolChoice = normalizeChatToolChoiceForMCP(textRequest.ToolChoice, mcpToolNames)
		if textRequest.Stream {
			lg.Debug("gateway tools run in buffered provider rounds")
			textRequest.Stream, textRequest.StreamOptions = false, nil
			meta.IsStream = false
		}
	}

	requestAdaptor = adaptorForServerTools(meta, requestAdaptor, chatDeclaresServerTool(textRequest))

	prices := resolveAttemptPrices(c, meta, textRequest.Model)
	if err := applyGoogleChatAdmission(meta, textRequest, false); err != nil {
		return wrapConvertRequestError(err)
	}
	if err := tooling.ValidateChatBuiltinTools(c, textRequest, meta, channel, requestAdaptor); err != nil {
		return openai.ErrorWrapper(err, builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	if searchErr := planChatClaudeWebSearch(c, meta, channel, requestAdaptor, textRequest, mcpToolNames); searchErr != nil {
		return searchErr
	}
	if limitErr := shareClaudeToolCalls(c, meta, textRequest, textRequest.MaxToolCalls, registry); limitErr != nil {
		return limitErr
	}
	if toolErr := planChatClaudeTools(c, meta, channel, requestAdaptor, textRequest, registry != nil); toolErr != nil {
		return toolErr
	}

	// Normalize provider-visible instructions, defaults and output limits
	// before counting or reserving. Conversion mutates the canonical chat view;
	// retain the serialized result for the single ordinary upstream dispatch.
	if requiresJSONSchemaDowngrade(meta, textRequest) {
		structuredjson.EnsureInstruction(textRequest)
		textRequest.ResponseFormat = nil
	}
	stampDefaultMaxTokens(meta, textRequest, prices.configs, resolvePricingAdaptor(meta))
	requestAdaptor.Init(meta)
	requestBody, err := getRequestBody(c, meta, textRequest, requestAdaptor, systemPromptReset)
	if err != nil {
		return wrapConvertRequestError(err)
	}

	promptUsage, bizErr := estimatePromptUsage(c, meta, textRequest)
	if bizErr != nil {
		logAdmissionFailure(c, "estimatePromptUsage", bizErr)
		return bizErr
	}
	meta.PromptTokens = promptUsage.PromptTokens
	attempt := &chatAttempt{c: c, ctx: gmw.Ctx(c), meta: meta, request: textRequest, adaptor: requestAdaptor, channel: channel, prices: prices,
		promptUsage: promptUsage, clientStream: clientStream, systemPromptReset: systemPromptReset, label: "chat_completions"}
	if bizErr := attempt.reserve(); bizErr != nil {
		return bizErr
	}
	defer billingAuditSafetyNet(c)
	defer attempt.track(func() int64 {
		return estimatePreConsumedQuota(preparedChatQuotaRequest(c, textRequest), convertedProcessingUsage(c, promptUsage), prices, meta, tierAdmissionPreparedPayload(c, textRequest))
	})()

	if registry != nil {
		return attempt.runToolLoop(registry, func(response *openai.TextResponse) *relaymodel.ErrorWithStatusCode {
			if chatProviderMetadataScope(meta) == relaymodel.ProviderMetadataNative {
				response = gemini.ChatResponseForWire(c, response)
			}
			var err error
			if clientStream {
				err = streamChatLoopAnswer(c, response)
			} else {
				c.Status(http.StatusOK)
				err = render.JSON{Data: response}.Render(c.Writer)
			}
			if err != nil {
				return openai.ErrorWrapper(err, "write_mcp_response_failed", http.StatusInternalServerError)
			}
			return nil
		})
	}

	// Dispatch the admitted provider payload. The checkpoint optimization may
	// replace just the input with a delta tied to the prior upstream response.
	// When that cannot preserve the admitted cache policy, replay the full body.
	if newBody, matched := matchChatCheckpoint(c, meta, textRequest); matched {
		requestBody = bytes.NewReader(newBody)
	}
	usage, respErr, done := attempt.exchange(requestBody)
	if done {
		return respErr
	}
	if respErr == nil {
		recordChatCheckpoint(c, meta, textRequest)
	}
	usage, charged, respErr := attempt.finalize(usage, respErr)
	attempt.settle(usage, charged, respErr, true)
	return respErr
}

// getRequestBody constructs the provider payload of a Chat or embeddings request: the
// caller's own bytes where the destination takes them as they are, a converted request
// elsewhere. Shared Chat DTOs exclude Claude-only controls without mutating caller-owned
// request fields.
func getRequestBody(c *gin.Context, meta *metalib.Meta, textRequest *relaymodel.GeneralOpenAIRequest, adaptor adaptor.Adaptor, systemPromptReset bool) (io.Reader, error) {
	c.Set(tierAdmissionProviderBodyKey, []byte(nil))
	originalBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "get raw request body")
	}
	scopeChatRequestForDestination(c, meta, textRequest)
	// Decide the tier here because raw passthrough never converts the request.
	if err := admitChatServiceTier(c, meta, textRequest); err != nil {
		return nil, errors.Wrap(err, "admit chat service tier")
	}

	var body []byte
	if takesCallerChatBody(meta, textRequest) {
		body, err = callerChatBody(c, meta, textRequest, originalBody)
	} else {
		body, err = convertedChatBody(c, meta, textRequest, adaptor, originalBody, systemPromptReset)
	}
	if err != nil {
		return nil, err
	}
	return finalizeChatProviderBody(c, meta, body)
}

// takesCallerChatBody reports whether the destination takes the caller's Chat payload
// without a conversion. Parameters: meta identifies the destination and request is the
// request with its defaults.
func takesCallerChatBody(meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest) bool {
	return request.ResponseFormat == nil &&
		!config.EnforceIncludeUsage &&
		(meta.APIType == apitype.OpenAI || (meta.APIType == apitype.Azure && !meta.AzureTargetsAnthropic())) &&
		meta.OriginModelName == meta.ActualModelName &&
		meta.ChannelType != channeltype.OpenAI &&
		meta.ChannelType != channeltype.Baichuan &&
		meta.ForcedSystemPrompt == "" &&
		// A Responses-wire upstream (Azure GPT-5, Responses-format compatible
		// channels) needs the converted body, never the raw Chat payload.
		!openai.ShouldForceResponseAPI(meta) &&
		// Provider-native embedding bodies (Doubao multimodal) are built by
		// ConvertRequest; the OpenAI bytes would reach the wrong schema.
		!openai.RequiresNativeEmbeddingBody(meta) &&
		!requiresGeminiCompatibleChatConversion(meta, request)
}

// callerChatBody returns the caller's payload for a destination that takes it, with its
// extensions normalized when it states some. Parameters: c carries the request, meta
// identifies the destination, request is the typed request and original the caller's bytes.
func callerChatBody(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, original []byte) ([]byte, error) {
	lg := gmw.GetLogger(c)
	c.Set(ctxkey.ConvertedRequest, request)
	// Gateway-emitted provider metadata that a client replays is scoped to the destination,
	// so a model switch never forwards it to a provider that rejects it.
	scope := chatProviderMetadataScope(meta)
	body, scopedCarriers, err := relaymodel.ScopeChatBodyProviderMetadata(original, scope)
	if err != nil {
		// The typed request is already scoped; normalize from it instead of unvetted bytes.
		lg.Debug("raw chat passthrough skipped: provider metadata scope failed", zap.Error(err))
		body = nil
	} else if scopedCarriers > 0 {
		lg.Debug("scoped gateway provider metadata in raw chat passthrough",
			zap.String("scope", scope.String()),
			zap.Int("scoped_carriers", scopedCarriers),
		)
	}
	if body != nil {
		body = scopePassthroughReasoning(c, meta, body)
	}
	// Decide on decoded root keys, never on byte substrings: a JSON escape or case-folded
	// spelling of extra_body (or of any typed field) must not bypass the allowlist below.
	if _, thinking := c.GetQuery("thinking"); body != nil && !thinking && chatRawPassthroughSafe(body) {
		return body, nil
	}
	typed, err := json.Marshal(scopeReplayedReasoning(c, meta, request))
	if err != nil {
		return nil, errors.Wrap(err, "marshal chat request for passthrough normalization")
	}
	merged, err := mergeCallerChatFields(c, original, typed, true)
	return merged, errors.Wrap(err, "normalize passthrough request fields")
}

// convertedChatBody converts the request for a destination with its own payload. When that
// is a Chat payload too, it keeps the caller's unknown fields (e.g. encrypted extensions)
// and extensions; Vertex managed open models use this envelope, native Gemini and Claude
// payloads do not. Parameters: c carries the request, meta identifies the destination,
// request is the typed request, adaptor converts it, original are the caller's bytes and
// systemPromptReset tells that the channel's prompt replaced the caller's.
func convertedChatBody(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, adaptor adaptor.Adaptor, original []byte, systemPromptReset bool) ([]byte, error) {
	typedTools := tooling.CollectChatTypedTools(request)
	converted, err := adaptor.ConvertRequest(c, meta.Mode, request)
	if err != nil {
		return nil, errors.Wrap(err, "convert request failed")
	}
	converted = scopeReplayedReasoning(c, meta, sanitizeConvertedChatFields(converted))
	c.Set(ctxkey.ConvertedRequest, converted)

	body, err := json.Marshal(converted)
	if err != nil {
		return nil, errors.Wrap(err, "marshal converted request failed")
	}
	if err := typedTools.Require(body); err != nil {
		return nil, errors.Wrap(err, "keep tools in converted request")
	}

	_, isChatPayload := converted.(*relaymodel.GeneralOpenAIRequest)
	if isChatPayload && (meta.APIType == apitype.OpenAI || meta.APIType == apitype.Azure || meta.APIType == apitype.VertexAI) {
		allowUnknown := rebuiltChatKeepsUnknownFields(meta, request, systemPromptReset)
		var omit []string
		if allowUnknown {
			if body, omit, err = keepCallerChatFields(meta, original, body); err != nil {
				return nil, errors.Wrap(err, "keep the caller's request fields")
			}
		}
		if meta.ChannelType == channeltype.GeminiOpenAICompatible && geminiUsesNestedReasoningEffort(meta, meta.ActualModelName) {
			omit = append(omit, "temperature", "top_p", "top_k")
		}
		if body, err = mergeCallerChatFields(c, original, body, allowUnknown, omit...); err != nil {
			return nil, errors.Wrap(err, "merge original request fields")
		}
	}
	gmw.GetLogger(c).Debug("converted request", zap.ByteString("json", body))
	return body, nil
}

// mergeCallerChatFields is mergeControlledPassthroughJSON for a Chat payload, with a
// diagnosis of what it changed. Parameters: c carries the logger; the others and the
// returned payload are those of that function.
func mergeCallerChatFields(c *gin.Context, original, updated []byte, allowUnknown bool, omit ...string) ([]byte, error) {
	merged, stats, changed, err := mergeControlledPassthroughJSON(original, updated, allowUnknown, omit...)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if changed && stats != (passthroughMergeStats{}) {
		gmw.GetLogger(c).Debug("merged chat request passthrough fields",
			zap.Bool("allow_unknown", allowUnknown),
			zap.Int("unknown_preserved", stats.UnknownPreserved),
			zap.Int("allowed_root_preserved", stats.AllowedRootPreserved),
			zap.Int("extra_body_merged", stats.ExtraBodyMerged),
			zap.Int("extra_body_skipped", stats.ExtraBodySkipped),
			zap.Int("extra_body_rejected", stats.ExtraBodyRejected),
		)
	}
	return merged, nil
}

// finalizeChatProviderBody applies destination-level wire policies to the final
// Chat provider bytes and records them as the exact payload admission prices.
// Parameters: c carries the request, meta identifies the destination and body
// is the serialized payload. It returns the reader to dispatch, or a client
// refusal (see applyClientPromptCacheOptions) raised before any reservation.
func finalizeChatProviderBody(c *gin.Context, meta *metalib.Meta, body []byte) (io.Reader, error) {
	body, err := applyClientPromptCacheOptions(c, meta, body)
	if err != nil {
		return nil, errors.Wrap(err, "apply prompt-cache controls")
	}
	if body, err = applyAttemptFields(meta, body); err != nil {
		return nil, errors.Wrap(err, "apply the choice of models")
	}
	recordStatedServiceTier(meta, body)
	c.Set(tierAdmissionProviderBodyKey, body)
	return bytes.NewBuffer(body), nil
}

// requiresJSONSchemaDowngrade reports whether the selected channel requires the legacy JSON-schema downgrade.
func requiresJSONSchemaDowngrade(meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest) bool {
	return request.ResponseFormat != nil && request.ResponseFormat.JsonSchema != nil && deepseekcompat.UsesDeepSeekAPIContract(meta)
}
