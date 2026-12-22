package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// responseCaptureWriter is a gin.ResponseWriter that captures the response body and status code
type responseCaptureWriter struct {
	gin.ResponseWriter
	body        bytes.Buffer
	status      int
	wroteHeader bool
	// header holds headers the upstream handler sets while it is captured.
	// They describe the captured Chat body (its Content-Length, upstream
	// Date/Server, ...), so they must not reach the client when the gateway
	// renders a different Responses body instead.
	header http.Header
}

// PreserveNativeChatParts marks a trusted internal conversion sink, never public Chat output.
// Responses and MCP consume native boundaries before choosing their final wire representation.
func (w *responseCaptureWriter) PreserveNativeChatParts() bool { return true }

// newResponseCaptureWriter creates a capture writer over w whose headers are
// kept apart from w until copyHeadersTo publishes them.
func newResponseCaptureWriter(w gin.ResponseWriter) *responseCaptureWriter {
	return &responseCaptureWriter{ResponseWriter: w, header: make(http.Header)}
}

// Header returns the captured header map, never the client's.
func (w *responseCaptureWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

// copyHeadersTo publishes the captured headers to dst for a response that is
// written verbatim from the captured body. Framing headers are skipped: the
// writer recomputes them for the bytes it actually sends.
func (w *responseCaptureWriter) copyHeadersTo(dst http.Header) {
	for key, values := range w.header {
		switch http.CanonicalHeaderKey(key) {
		case "Content-Length", "Transfer-Encoding", "Content-Encoding":
			continue
		}
		dst[key] = append([]string(nil), values...)
	}
}

// Write writes data to the captured body
func (w *responseCaptureWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(data)
}

// WriteString writes a string to the captured body
func (w *responseCaptureWriter) WriteString(s string) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.WriteString(s)
}

// WriteHeader sets the status code
func (w *responseCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.wroteHeader = true
}

// WriteHeaderNow ensures the header is written
func (w *responseCaptureWriter) WriteHeaderNow() {
	if !w.wroteHeader {
		w.status = w.ResponseWriter.Status()
		if w.status == 0 {
			w.status = http.StatusOK
		}
		w.wroteHeader = true
	}
}

// StatusCode returns the captured status code
func (w *responseCaptureWriter) StatusCode() int {
	if w.status > 0 {
		return w.status
	}
	if code := w.ResponseWriter.Status(); code > 0 {
		return code
	}
	return http.StatusOK
}

// BodyBytes returns the captured body as bytes
func (w *responseCaptureWriter) BodyBytes() []byte {
	return w.body.Bytes()
}

// HeaderWritten returns true if the header has been written
func (w *responseCaptureWriter) HeaderWritten() bool {
	return w.wroteHeader
}

// Written returns true if any data has been written
func (w *responseCaptureWriter) Written() bool {
	if w.wroteHeader || w.body.Len() > 0 {
		return true
	}
	return w.ResponseWriter.Written()
}

// Size returns the size of the captured body
func (w *responseCaptureWriter) Size() int {
	if w.body.Len() > 0 {
		return w.body.Len()
	}
	return w.ResponseWriter.Size()
}

// getResponseAPIRequestBody gets the request body for Response API requests
func getResponseAPIRequestBody(c *gin.Context, meta *metalib.Meta, responseAPIRequest *openai.ResponseAPIRequest, adaptor adaptor.Adaptor) (io.Reader, error) {
	lg := gmw.GetLogger(c)
	// Preserve compatible raw fields only within the admitted billing boundary.
	rawBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "get raw Response API request body")
	}

	// Scope (or withhold) prompt_cache_key for this destination before the raw
	// body is rebuilt; the client's raw value is never forwarded.
	if responseAPIRequest != nil {
		openai.ScopePromptCacheKey(lg, meta, &responseAPIRequest.PromptCacheKey, "responses")
		if err := admitResponseServiceTier(c, meta, responseAPIRequest, rawBody); err != nil {
			return nil, errors.Wrap(err, "admit Responses service tier")
		}
	}
	patched, stats, changed, err := normalizeResponseAPIRawBody(rawBody, responseAPIRequest, meta.ChannelType)
	if err != nil {
		return nil, errors.Wrap(err, "normalize Response API request body")
	}
	if config.DebugEnabled && changed {
		// Avoid logging the payload; only emit shape/count diagnostics.
		lg.Debug("normalized Response API request payload",
			zap.Int("assistant_input_text_fixed", stats.AssistantInputTextFixed),
			zap.Int("non_assistant_output_text_fixed", stats.NonAssistantOutputTextFixed),
			zap.Int("reasoning_summary_fixed", stats.ReasoningSummaryFixed),
			zap.Int("embedded_image_dataurl_redacted", stats.DataURLRedacted),
			zap.Int("embedded_image_dataurl_redacted_bytes", stats.DataURLRedactedBytes),
			zap.Int("provider_metadata_removed", stats.ProviderMetadataRemoved),
		)
	}

	if patched, err = applyAttemptFields(meta, patched); err != nil {
		return nil, errors.Wrap(err, "apply the admitted request fields")
	}
	return bytes.NewReader(patched), nil
}

// normalizeResponseAPIRawBody normalizes native Responses payloads and typed fallbacks.
// Parameters: rawBody is the original payload, request holds sanitized fields,
// and channelType selects provider semantics. Returns: normalized JSON, content
// statistics, whether the payload changed, and a wrapped error when preparation fails.
func normalizeResponseAPIRawBody(rawBody []byte, request *openai.ResponseAPIRequest, channelType int) ([]byte, openai.ResponseAPIInputContentNormalizationStats, bool, error) {
	var stats openai.ResponseAPIInputContentNormalizationStats
	if request == nil {
		return nil, stats, false, errors.New("Response API billing validation requires a typed request")
	}
	if err := validateResponseToolSearchInput(request.Input); err != nil {
		return nil, stats, false, err
	}
	if err := validateNativeResponseToolBilling(request.Tools); err != nil {
		return nil, stats, false, err
	}

	normalizeResponseProviderReasoning(request, channelType)

	// Rebuild unavailable raw input from the typed request, then run it through
	// the same normalization and controlled extension merge as ordinary input.
	// Returning json.Marshal(request) here would leak extra_body to the wire
	// and skip query-injected thinking settings and content normalization.
	usedTypedFallback := false
	var root map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &root); err != nil {
		patched, marshalErr := json.Marshal(request)
		if marshalErr != nil {
			return rawBody, stats, false, errors.Wrap(marshalErr, "marshal response API request for fallback")
		}
		// Discard any partially decoded fields from the invalid original body.
		root = nil
		if decodeErr := json.Unmarshal(patched, &root); decodeErr != nil {
			return rawBody, stats, false, errors.Wrap(decodeErr, "decode typed response API fallback")
		}
		rawBody = patched
		usedTypedFallback = true
	}

	if root == nil {
		return nil, stats, false, errors.New("Response API request body must be a JSON object")
	}
	// Inspect the actual raw history too: a separately supplied typed request
	// must not authorize a different catalog in passthrough input.
	if rawInput, ok := root["input"]; ok {
		items, err := openai.InspectResponseToolSearchInput(rawInput)
		if err != nil {
			return nil, stats, false, err
		}
		if err := validateResponseToolSearchItems(items); err != nil {
			return nil, stats, false, err
		}
	}
	// Never forward any spelling of the background flag (#483). Stripping here
	// also forces a re-marshal, so exact duplicate keys in the raw body cannot
	// survive on the unchanged-raw passthrough path below.
	changed := openai.StripResponseBackgroundKeys(root)
	guardChanged, guardErr := normalizeNativeOpenAIControls(root, request.Model, channelType)
	if guardErr != nil {
		return nil, stats, false, errors.Wrap(guardErr, "validate native OpenAI priced controls")
	}
	changed = changed || guardChanged
	for key := range root {
		if nativeResponseRootDenied(key) || !nativeResponseRootAllowed(key) || key == maxTurnsRootKey && channelType != channeltype.XAI {
			delete(root, key)
			changed = true
		}
	}
	if keyChanged, err := syncResponsePromptCacheKey(root, request.PromptCacheKey); err != nil {
		return nil, stats, false, err
	} else if keyChanged {
		changed = true
	}

	// The typed tier is the admitted one (admitResponseServiceTier).
	if tierChanged, err := syncResponseServiceTier(root, request.ServiceTier); err != nil {
		return nil, stats, false, err
	} else if tierChanged {
		changed = true
	}

	if request.Model != "" {
		modelBytes, err := json.Marshal(request.Model)
		if err != nil {
			return nil, stats, false, errors.Wrap(err, "marshal mapped model value")
		}
		if existing, ok := root["model"]; !ok || !bytes.Equal(existing, modelBytes) {
			root["model"] = modelBytes
			changed = true
		}
	}

	// Sync previous_response_id from the typed request so the same-provider handle
	// rewrite (ST-021) actually reaches the upstream. In the common case the typed
	// value equals the raw value and this is a no-op. The typed value is the only
	// one resolveNativePreviousResponse owner-resolved, so a raw parent the typed
	// request does not carry (for example a JSON body sent with a non-JSON
	// Content-Type, whose typed view is bound from the query) was never authorized
	// and is removed instead of forwarded.
	if request.PreviousResponseId == nil {
		if _, ok := root["previous_response_id"]; ok {
			delete(root, "previous_response_id")
			changed = true
		}
	} else {
		prevBytes, err := json.Marshal(*request.PreviousResponseId)
		if err != nil {
			return nil, stats, false, errors.Wrap(err, "marshal previous_response_id")
		}
		if existing, ok := root["previous_response_id"]; !ok || !bytes.Equal(existing, prevBytes) {
			root["previous_response_id"] = prevBytes
			changed = true
		}
	}

	if request.ToolChoice == nil {
		if _, ok := root["tool_choice"]; ok {
			delete(root, "tool_choice")
			changed = true
		}
	} else {
		choiceBytes, err := json.Marshal(request.ToolChoice)
		if err != nil {
			return nil, stats, false, errors.Wrap(err, "marshal request tool_choice")
		}
		if existing, ok := root["tool_choice"]; !ok || !bytes.Equal(existing, choiceBytes) {
			root["tool_choice"] = choiceBytes
			changed = true
		}
	}

	if request.Temperature == nil {
		if _, ok := root["temperature"]; ok {
			delete(root, "temperature")
			changed = true
		}
	}

	if request.TopP == nil {
		if _, ok := root["top_p"]; ok {
			delete(root, "top_p")
			changed = true
		}
	}

	if request.Text == nil {
		if _, ok := root["text"]; ok {
			delete(root, "text")
			changed = true
		}
	} else {
		textBytes, err := json.Marshal(request.Text)
		if err != nil {
			return nil, stats, false, errors.Wrap(err, "marshal sanitized response text config")
		}
		if existing, ok := root["text"]; !ok || !bytes.Equal(existing, textBytes) {
			root["text"] = textBytes
			changed = true
		}
	}

	// Normalize the typed summary before synchronizing all known reasoning
	// fields. The query path may have changed effort even when summary is valid.
	if request.Reasoning != nil && (channelType == channeltype.OpenAI || channelType == channeltype.Azure) {
		norm := openai.NormalizeResponseReasoningSummaryForModel(request.Model, request.Reasoning)
		if norm.Changed {
			stats.ReasoningSummaryFixed++
		}
	}
	if reasoningChanged, err := syncResponseReasoning(root, request.Reasoning); err != nil {
		return nil, stats, false, errors.Wrap(err, "synchronize Response API reasoning")
	} else {
		changed = changed || reasoningChanged
	}

	// Make query-injected allowlisted extensions visible to the common merge.
	// Its raw-first precedence still preserves explicit client extension values.
	if len(request.ExtraBody) > 0 {
		extraBody, err := json.Marshal(request.ExtraBody)
		if err != nil {
			return nil, stats, false, errors.Wrap(err, "marshal response extra_body")
		}
		root["extra_body"] = extraBody
		changed = true
	}

	// Clients replay the extra_content carriers the gateway emits for Gemini turns; native
	// Responses providers define no such field on input items and reject unknown parameters.
	if rawInput, ok := root["input"]; ok && len(rawInput) > 0 {
		scopedInput, removed, err := relaymodel.StripResponsesInputProviderMetadata(rawInput)
		if err != nil {
			return nil, stats, false, errors.Wrap(err, "strip gateway provider metadata from response input")
		}
		if removed > 0 {
			root["input"] = scopedInput
			stats.ProviderMetadataRemoved += removed
			changed = true
		}
	}

	// Backward-compat: normalize historical assistant/user message content item types.
	// Some clients send assistant history with type=input_text, but OpenAI expects output_text (or refusal) for assistant.
	if rawInput, ok := root["input"]; ok && len(rawInput) > 0 {
		parsed := openai.ResponseAPIInput{}
		if err := json.Unmarshal(rawInput, &parsed); err == nil {
			inputStats, inputChanged := openai.NormalizeResponseAPIInputContentTypes(&parsed)
			dataURLStats, dataURLChanged := openai.NormalizeResponseAPIInputEmbeddedImageDataURLs(&parsed)
			// Gateway Claude thinking envelopes are only replayable on Claude
			// fallback routes; a native provider would reject them as invalid
			// encrypted reasoning after a client switches channels mid-session.
			envelopesStripped := openai.StripResponseGatewayClaudeReasoning(&parsed) > 0
			if inputChanged || dataURLChanged || envelopesStripped {
				stats.AssistantInputTextFixed += inputStats.AssistantInputTextFixed
				stats.NonAssistantOutputTextFixed += inputStats.NonAssistantOutputTextFixed
				stats.DataURLRedacted += dataURLStats.DataURLRedacted
				stats.DataURLRedactedBytes += dataURLStats.DataURLRedactedBytes
				request.Input = parsed
				inputBytes, err := json.Marshal(parsed)
				if err != nil {
					return nil, stats, false, errors.Wrap(err, "marshal normalized response input")
				}
				root["input"] = inputBytes
				changed = true
			}
		}
	}

	if len(request.Tools) == 0 {
		if _, ok := root["tools"]; ok {
			delete(root, "tools")
			changed = true
		}
	} else {
		toolsBytes, err := json.Marshal(request.Tools)
		if err != nil {
			return nil, stats, false, errors.Wrap(err, "marshal sanitized response tools")
		}

		// Compare only the typed representation to determine whether sanitization
		// actually changed the tools. If it did not, retain the raw array so custom
		// provider fields (for example Codex apply_patch grammar metadata) survive
		// native Responses passthrough.
		existing, exists := root["tools"]
		typedToolsChanged := true
		if exists {
			var originalTools []openai.ResponseAPITool
			if err := json.Unmarshal(existing, &originalTools); err == nil {
				if originalTypedBytes, err := json.Marshal(originalTools); err == nil {
					typedToolsChanged = !bytes.Equal(originalTypedBytes, toolsBytes)
				}
			}
		}
		if !exists || typedToolsChanged {
			if exists {
				mergedTools, mergeErr := mergeResponseToolsPreservingUnknown(existing, request.Tools)
				if mergeErr != nil {
					return nil, stats, false, errors.Wrap(mergeErr, "merge sanitized response tools")
				}
				toolsBytes = mergedTools
			}
			root["tools"] = toolsBytes
			changed = true
		}
	}

	if !changed {
		merged, _, mergeChanged, err := mergeControlledPassthroughJSON(rawBody, rawBody, false)
		if err != nil {
			return nil, stats, false, errors.Wrap(err, "merge response passthrough fields")
		}
		return merged, stats, usedTypedFallback || mergeChanged, nil
	}

	patched, err := json.Marshal(root)
	if err != nil {
		return nil, stats, false, errors.Wrap(err, "marshal patched Response API request")
	}

	merged, _, mergeChanged, err := mergeControlledPassthroughJSON(rawBody, patched, false)
	if err != nil {
		return nil, stats, false, errors.Wrap(err, "merge response passthrough fields")
	}

	return merged, stats, usedTypedFallback || (changed || mergeChanged) && !bytes.Equal(rawBody, merged), nil
}

// mergeResponseToolsPreservingUnknown overlays sanitized typed tool fields on
// their original raw objects while retaining provider extensions unknown to
// one-api. The returned JSON array follows the sanitized tool order.
func mergeResponseToolsPreservingUnknown(original json.RawMessage, sanitized []openai.ResponseAPITool) ([]byte, error) {
	var rawTools []json.RawMessage
	if err := json.Unmarshal(original, &rawTools); err != nil {
		return nil, errors.Wrap(err, "unmarshal raw response tools")
	}
	var originalTools []openai.ResponseAPITool
	if err := json.Unmarshal(original, &originalTools); err != nil {
		return nil, errors.Wrap(err, "unmarshal typed response tools")
	}

	used := make([]bool, len(originalTools))
	merged := make([]json.RawMessage, 0, len(sanitized))
	for _, sanitizedTool := range sanitized {
		match := -1
		identity := responseToolIdentity(sanitizedTool)
		for idx := range originalTools {
			if used[idx] || responseToolIdentity(originalTools[idx]) != identity {
				continue
			}
			match = idx
			break
		}

		sanitizedBytes, err := json.Marshal(sanitizedTool)
		if err != nil {
			return nil, errors.Wrap(err, "marshal sanitized response tool")
		}
		if match < 0 || match >= len(rawTools) {
			merged = append(merged, sanitizedBytes)
			continue
		}
		used[match] = true

		originalTypedBytes, err := json.Marshal(originalTools[match])
		if err == nil && bytes.Equal(originalTypedBytes, sanitizedBytes) {
			merged = append(merged, rawTools[match])
			continue
		}

		var rawObject map[string]json.RawMessage
		if err := json.Unmarshal(rawTools[match], &rawObject); err != nil {
			merged = append(merged, sanitizedBytes)
			continue
		}
		var sanitizedObject map[string]json.RawMessage
		if err := json.Unmarshal(sanitizedBytes, &sanitizedObject); err != nil {
			return nil, errors.Wrap(err, "unmarshal sanitized response tool")
		}
		if strings.EqualFold(strings.TrimSpace(sanitizedTool.Type), "namespace") {
			if originalChildren, ok := rawObject["tools"]; ok {
				children, err := mergeResponseToolsPreservingUnknown(originalChildren, sanitizedTool.Tools)
				if err != nil {
					return nil, errors.Wrap(err, "merge response namespace children")
				}
				sanitizedObject["tools"] = children
			}
		}
		for _, key := range responseToolKnownJSONKeys {
			delete(rawObject, key)
		}
		for key, value := range sanitizedObject {
			rawObject[key] = value
		}
		mergedBytes, err := json.Marshal(rawObject)
		if err != nil {
			return nil, errors.Wrap(err, "marshal merged response tool")
		}
		merged = append(merged, mergedBytes)
	}

	result, err := json.Marshal(merged)
	if err != nil {
		return nil, errors.Wrap(err, "marshal merged response tool array")
	}
	return result, nil
}

var responseToolKnownJSONKeys = []string{
	"type", "name", "description", "parameters", "function", "tools", "format", "strict", "defer_loading",
	"search_context_size", "filters", "user_location",
	"server_label", "server_url", "require_approval", "allowed_tools", "headers",
}

// responseToolIdentity returns a stable matching key for correlating a typed
// sanitized tool with its original raw object.
func responseToolIdentity(tool openai.ResponseAPITool) string {
	name := tool.Name
	if tool.Function != nil && tool.Function.Name != "" {
		name = tool.Function.Name
	}
	return strings.ToLower(strings.TrimSpace(tool.Type)) + "\x00" + name + "\x00" + tool.ServerLabel
}
