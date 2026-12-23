package controller

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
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

// getResponseAPIRequestBody returns the provider body of a native Responses request:
// the client's body with every field the gateway admitted, mapped or scoped replaced.
// Parameters: c holds the client's body, meta is the attempt and responseAPIRequest the
// admitted request, whose service tier and cache key it settles.
func getResponseAPIRequestBody(c *gin.Context, meta *metalib.Meta, responseAPIRequest *openai.ResponseAPIRequest) ([]byte, error) {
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
	return patched, nil
}

// normalizeResponseAPIRawBody returns the provider body of a native Responses request.
// Parameters: rawBody is the client's body, request holds the admitted fields, which
// replace the client's, and channelType selects provider semantics. Returns: the body,
// which is rawBody itself when nothing had to change, what the content normalization
// did, whether the body changed, and a refusal or a wrapped error.
func normalizeResponseAPIRawBody(rawBody []byte, request *openai.ResponseAPIRequest, channelType int) ([]byte, openai.ResponseAPIInputContentNormalizationStats, bool, error) {
	var stats openai.ResponseAPIInputContentNormalizationStats
	refuse := func(err error) ([]byte, openai.ResponseAPIInputContentNormalizationStats, bool, error) {
		return nil, stats, false, err
	}
	if request == nil {
		return refuse(errors.New("Response API billing validation requires a typed request"))
	}
	if err := validateResponseToolSearchInput(request.Input); err != nil {
		return refuse(err)
	}
	if err := validateNativeResponseToolBilling(request.Tools); err != nil {
		return refuse(err)
	}
	normalizeResponseProviderReasoning(request, channelType)

	// A body that is not JSON is rebuilt from the typed request and takes the same
	// path: sending that request as it is would leak extra_body to the wire.
	var root map[string]json.RawMessage
	rebuilt := json.Unmarshal(rawBody, &root) != nil
	if rebuilt {
		var err error
		if rawBody, err = json.Marshal(request); err != nil {
			return refuse(errors.Wrap(err, "marshal response API request for fallback"))
		}
		root = nil // the invalid body may have been decoded in part
		if err = json.Unmarshal(rawBody, &root); err != nil {
			return refuse(errors.Wrap(err, "decode typed response API fallback"))
		}
	}
	if root == nil {
		return refuse(errors.New("Response API request body must be a JSON object"))
	}
	original := maps.Clone(root)
	// Inspect the actual raw history too: a separately supplied typed request
	// must not authorize a different catalog in passthrough input.
	if rawInput, ok := root["input"]; ok {
		items, err := openai.InspectResponseToolSearchInput(rawInput)
		if err != nil {
			return refuse(err)
		}
		if err := validateResponseToolSearchItems(items); err != nil {
			return refuse(err)
		}
	}

	// Never forward any spelling of the background flag (#483). Stripping here
	// also forces a re-marshal, so exact duplicate keys in the raw body cannot
	// survive on the unchanged path below.
	changed := openai.StripResponseBackgroundKeys(root)
	var fieldErr error
	apply := func(fieldChanged bool, err error) {
		changed, fieldErr = changed || fieldChanged, cmp.Or(fieldErr, err)
	}
	apply(normalizeNativeOpenAIControls(root, request.Model, channelType))
	if fieldErr != nil {
		return refuse(errors.Wrap(fieldErr, "validate native OpenAI priced controls"))
	}
	for key := range root {
		if nativeResponseRootDenied(key) || !nativeResponseRootAllowed(key) || key == maxTurnsRootKey && channelType != channeltype.XAI {
			delete(root, key)
			changed = true
		}
	}

	apply(syncResponsePromptCacheKey(root, request.PromptCacheKey))
	if request.ServiceTier != nil { // the admitted one, see admitResponseServiceTier
		apply(syncRootField(root, serviceTierRootKey, request.ServiceTier, true))
	}
	if request.Model != "" {
		apply(syncRootField(root, "model", request.Model, true))
	}
	// Only the typed parent was resolved for its owner. A raw one that the typed
	// request does not carry was never authorized and is removed, for example in a
	// JSON body with a non-JSON Content-Type, whose typed view is bound from the query.
	apply(syncRootField(root, "previous_response_id", request.PreviousResponseId, request.PreviousResponseId != nil))
	apply(syncRootField(root, "tool_choice", request.ToolChoice, request.ToolChoice != nil))
	apply(syncRootField(root, "text", request.Text, request.Text != nil))
	if request.Temperature == nil {
		apply(syncRootField(root, "temperature", nil, false))
	}
	if request.TopP == nil {
		apply(syncRootField(root, "top_p", nil, false))
	}

	// Normalize the typed summary before synchronizing all known reasoning
	// fields. The query path may have changed effort even when summary is valid.
	if request.Reasoning != nil && (channelType == channeltype.OpenAI || channelType == channeltype.Azure) &&
		openai.NormalizeResponseReasoningSummaryForModel(request.Model, request.Reasoning).Changed {
		stats.ReasoningSummaryFixed++
	}
	reasoningChanged, err := syncResponseReasoning(root, request.Reasoning)
	apply(reasoningChanged, errors.Wrap(err, "synchronize Response API reasoning"))
	// Make query-injected allowlisted extensions visible to the common merge.
	// Its raw-first precedence still preserves explicit client extension values.
	if len(request.ExtraBody) > 0 {
		apply(syncRootField(root, extraBodyKey, request.ExtraBody, true))
		changed = true
	}
	apply(normalizeResponseRawInput(root, request, &stats))
	apply(syncResponseTools(root, request.Tools))
	if fieldErr != nil {
		return refuse(fieldErr)
	}

	_, merged, err := mergeControlledPassthrough(original, root, false)
	if err != nil {
		return refuse(errors.Wrap(err, "merge response passthrough fields"))
	}
	if !changed && !merged {
		return rawBody, stats, rebuilt, nil
	}
	wire, err := json.Marshal(root)
	if err != nil {
		return refuse(errors.Wrap(err, "marshal patched Response API request"))
	}
	return wire, stats, rebuilt || !bytes.Equal(rawBody, wire), nil
}

// syncRootField makes a decoded request body state value under key, or not state key at
// all when stated is false. It reports whether the body changed, or an encoding error.
func syncRootField(root map[string]json.RawMessage, key string, value any, stated bool) (bool, error) {
	if !stated {
		_, exists := root[key]
		delete(root, key)
		return exists, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return false, errors.Wrapf(err, "encode request field %s", key)
	}
	if bytes.Equal(root[key], encoded) {
		return false, nil
	}
	root[key] = encoded
	return true, nil
}

// normalizeResponseRawInput rewrites the input history of a decoded Responses body into
// what a native provider accepts. Parameters: root is the body, request receives the
// normalized input and stats counts the changes. It reports whether root changed.
func normalizeResponseRawInput(root map[string]json.RawMessage, request *openai.ResponseAPIRequest, stats *openai.ResponseAPIInputContentNormalizationStats) (bool, error) {
	rawInput := root["input"]
	if len(rawInput) == 0 {
		return false, nil
	}
	// Clients replay the extra_content carriers the gateway emits for Gemini turns; native
	// Responses providers define no such field on input items and reject unknown parameters.
	scoped, removed, err := relaymodel.StripResponsesInputProviderMetadata(rawInput)
	if err != nil {
		return false, errors.Wrap(err, "strip gateway provider metadata from response input")
	}
	if removed > 0 {
		root["input"], rawInput = scoped, scoped
		stats.ProviderMetadataRemoved += removed
	}

	var parsed openai.ResponseAPIInput
	if json.Unmarshal(rawInput, &parsed) != nil {
		return removed > 0, nil
	}
	// Some clients send assistant history as input_text, but OpenAI expects output_text.
	inputStats, inputChanged := openai.NormalizeResponseAPIInputContentTypes(&parsed)
	dataURLStats, dataURLChanged := openai.NormalizeResponseAPIInputEmbeddedImageDataURLs(&parsed)
	// Gateway Claude thinking envelopes are only replayable on Claude fallback routes; a
	// native provider would reject them as invalid encrypted reasoning after a client
	// switches channels mid-session.
	envelopesStripped := openai.StripResponseGatewayClaudeReasoning(&parsed) > 0
	if !inputChanged && !dataURLChanged && !envelopesStripped {
		return removed > 0, nil
	}
	stats.AssistantInputTextFixed += inputStats.AssistantInputTextFixed
	stats.NonAssistantOutputTextFixed += inputStats.NonAssistantOutputTextFixed
	stats.DataURLRedacted += dataURLStats.DataURLRedacted
	stats.DataURLRedactedBytes += dataURLStats.DataURLRedactedBytes
	request.Input = parsed
	_, err = syncRootField(root, "input", parsed, true)
	return true, err
}

// syncResponseTools makes a decoded Responses body declare the admitted tools. The raw
// array is kept when sanitization changed nothing, so provider fields the gateway does
// not model (for example the grammar metadata of Codex apply_patch) survive. It reports
// whether root changed.
func syncResponseTools(root map[string]json.RawMessage, tools []openai.ResponseAPITool) (bool, error) {
	existing, exists := root["tools"]
	if len(tools) == 0 || !exists {
		return syncRootField(root, "tools", tools, len(tools) > 0)
	}
	admitted, err := json.Marshal(tools)
	if err != nil {
		return false, errors.Wrap(err, "marshal sanitized response tools")
	}
	var stated []openai.ResponseAPITool
	if json.Unmarshal(existing, &stated) == nil {
		if encoded, err := json.Marshal(stated); err == nil && bytes.Equal(encoded, admitted) {
			return false, nil
		}
	}
	if root["tools"], err = mergeResponseToolsPreservingUnknown(existing, tools); err != nil {
		return false, errors.Wrap(err, "merge sanitized response tools")
	}
	return true, nil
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
