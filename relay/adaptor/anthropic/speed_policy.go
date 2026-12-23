package anthropic

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

const (
	// claudeSpeedField is the Messages API control that selects fast inference.
	claudeSpeedField = "speed"
	// claudeInferenceGeoField is the Messages API control that pins inference to a location.
	claudeInferenceGeoField = "inference_geo"
	// claudeFallbacksField lists the models that may answer a declined request.
	claudeFallbacksField = "fallbacks"
	// claudeCacheControlField asks for automatic prompt caching at the request root.
	claudeCacheControlField = "cache_control"

	// claudeStandardSpeed is the default inference speed.
	claudeStandardSpeed = "standard"
	// claudeFastSpeed is the premium inference speed.
	claudeFastSpeed = "fast"
)

// ProcessingPolicy states which price-changing processing controls one hosting
// platform serves for Claude models. Anthropic bills speed "fast" at twice the
// standard rate and inference_geo "us" at 1.1 times the standard rate, but not
// every platform offers them for every model. A control the platform does not
// serve is refused before dispatch, so a caller never pays for processing it
// did not get and the gateway never settles premium work at a standard price.
//
// The same policy covers a native Messages body, the root and extra_body of a
// Chat Completions request and a Responses request, because each of them is
// checked at conversion and again on the final provider body.
// Sources (verified 2026-12-22):
//   - https://platform.claude.com/docs/en/build-with-claude/fast-mode
//   - https://platform.claude.com/docs/en/manage-claude/data-residency
//   - https://platform.claude.com/docs/en/build-with-claude/prompt-caching
//   - https://platform.claude.com/docs/en/build-with-claude/pdf-support
type ProcessingPolicy struct {
	// platform names the host in refusals.
	platform string
	// fastModels lists the models served at speed "fast" and fastAdvice tells a
	// refused caller how else the platform offers it.
	fastModels []string
	fastAdvice string
	// inferenceGeo reports whether the platform accepts inference_geo, and
	// geoAdvice tells a refused caller what selects the location instead.
	inferenceGeo bool
	geoAdvice    string
	// automaticCaching reports whether the platform accepts cache_control at the
	// request root, which bills cache writes like an explicit breakpoint.
	automaticCaching bool
	// urlDocuments reports whether the platform reads a document by URL.
	urlDocuments bool
}

var (
	// FirstPartyProcessing is the policy of the Claude API.
	FirstPartyProcessing = ProcessingPolicy{platform: "the Claude API", fastModels: fastSpeedModels, inferenceGeo: true,
		automaticCaching: true, urlDocuments: true}
	// VertexProcessing is the policy of Claude models on Google Vertex AI.
	VertexProcessing = ProcessingPolicy{platform: "Vertex AI", fastModels: VertexFastSpeedModels,
		geoAdvice: "the channel's region selects the location", automaticCaching: true}
	// BedrockProcessing is the policy of Claude models on Amazon Bedrock.
	BedrockProcessing = ProcessingPolicy{platform: "Amazon Bedrock",
		geoAdvice: "the channel's region or inference profile selects the location"}
	// FoundryProcessing is the policy of Claude models on Azure AI Foundry.
	FoundryProcessing = ProcessingPolicy{platform: "Azure AI Foundry",
		fastAdvice: "; request a deployment of the \"-fast\" model instead, without speed",
		geoAdvice:  "the deployment type selects the location", automaticCaching: true, urlDocuments: true}
)

// VertexFastSpeedModels lists the models Vertex AI serves at speed "fast"
// (verified 2026-12-22).
// https://platform.claude.com/docs/en/build-with-claude/fast-mode#feature-availability
var VertexFastSpeedModels = []string{"claude-opus-5-6", "claude-fable-5-2", "claude-mythos-5-2"}

// requestProcessingPolicy returns the policy of the platform the current attempt
// is sent to. Parameters: c may be nil or carry no relay metadata, which selects
// the Claude API.
func requestProcessingPolicy(c *gin.Context) ProcessingPolicy {
	if c == nil {
		return FirstPartyProcessing
	}
	value, _ := c.Get(ctxkey.Meta)
	m, _ := value.(*meta.Meta)
	if m == nil {
		return FirstPartyProcessing
	}
	switch m.ChannelType {
	case channeltype.VertextAI:
		return VertexProcessing
	case channeltype.AwsClaude:
		return BedrockProcessing
	case channeltype.Azure:
		return FoundryProcessing
	default:
		return FirstPartyProcessing
	}
}

// PrepareBody applies Prepare to the body of a relayed request and remembers the
// processing it asks for, which completes the response receipt. Parameters: c is
// the request context and may be nil; name and body are those of Prepare.
// Returns: the results of Prepare.
func (p ProcessingPolicy) PrepareBody(c *gin.Context, name string, body []byte) ([]byte, error) {
	prepared, err := p.Prepare(name, body)
	if err != nil {
		return nil, err
	}
	recordRequestedInference(c, name, prepared)
	return prepared, nil
}

// Prepare checks the processing controls of a final provider body and pins the
// speed of its fallback attempts. The root keys are scanned in decoded form, so
// escaped, case-folded and duplicated spellings cannot hide a value from this
// check while the raw body is forwarded.
//
// The provider reports the speed of the opening attempt only, so a fallback
// attempt has a known price only at a known speed: every entry of a fast request
// is set to standard speed. Parameters: name is the canonical provider model and
// body the prepared JSON. Returns: the body to send, which is the unchanged input
// slice unless an entry was pinned, or an adaptor.UnbillableRequestControl
// refusal (HTTP 400). A body that is not one JSON object is returned unchanged,
// because the provider rejects it without performing billable work.
func (p ProcessingPolicy) Prepare(name string, body []byte) ([]byte, error) {
	fields, err := processingFields(body, claudeSpeedField, claudeInferenceGeoField, claudeFallbacksField)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return body, nil
	}
	controls, err := p.controls(name, fields[claudeSpeedField], fields[claudeInferenceGeoField])
	if err != nil {
		return nil, err
	}
	fallbacks, err := pinFallbackSpeeds(fields[claudeFallbacksField], controls.speed == claudeFastSpeed)
	if err != nil {
		return nil, err
	}
	if fallbacks == nil {
		return body, nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, errors.Wrap(err, "validation failed: invalid Claude JSON")
	}
	root[claudeFallbacksField] = fallbacks
	return encodeClaudeJSON(root)
}

// processingControls are the validated processing controls of one request, each
// empty when the request leaves the choice to the provider.
type processingControls struct {
	speed, inferenceGeo string
	// cacheControl is the root prompt-cache control of a converted request.
	cacheControl json.RawMessage
}

// controls validates the two decoded control values against the policy.
// Parameters: name is the canonical provider model; speed and geo are raw JSON
// values and may be empty. Returns: the requested values or a refusal.
func (p ProcessingPolicy) controls(name string, speed, geo json.RawMessage) (processingControls, error) {
	var requested processingControls
	var err error
	if requested.speed, err = processingValue(claudeSpeedField, speed); err != nil {
		return processingControls{}, err
	}
	if requested.inferenceGeo, err = processingValue(claudeInferenceGeoField, geo); err != nil {
		return processingControls{}, err
	}
	switch requested.speed {
	case "", claudeStandardSpeed:
	case claudeFastSpeed:
		served := slices.ContainsFunc(p.fastModels, func(served string) bool { return model.SameProviderModel(served, name) })
		if !served {
			return processingControls{}, adaptor.UnbillableRequestControl(errors.Errorf(
				"validation failed: Claude fast mode is not available for model %q on %s; omit speed or set it to \"standard\"%s", name, p.platform, p.fastAdvice))
		}
	default:
		return processingControls{}, adaptor.UnbillableRequestControl(errors.New("validation failed: speed must be \"standard\" or \"fast\" (fast mode)"))
	}
	if requested.inferenceGeo != "" && !p.inferenceGeo {
		return processingControls{}, adaptor.UnbillableRequestControl(errors.Errorf(
			"validation failed: inference_geo is not available on %s; %s", p.platform, p.geoAdvice))
	}
	return requested, nil
}

// convertedControls returns the processing controls of a Chat Completions or
// Responses request, which neither schema declares: they may be sent at the root
// of the inbound body, where Anthropic's SDK puts them, or in extra_body.
// Parameters: c carries the inbound body and may be nil, name is the canonical
// provider model and extraBody the decoded extension object. Returns: the
// validated controls, or a refusal for a conflicting or unavailable control.
func (p ProcessingPolicy) convertedControls(c *gin.Context, name string, extraBody map[string]any) (processingControls, error) {
	fields := map[string]json.RawMessage{}
	if c != nil && c.Request != nil && c.Request.Body != nil {
		body, err := common.GetRequestBody(c)
		if err != nil {
			return processingControls{}, errors.Wrap(err, "read Claude processing controls")
		}
		if fields, err = processingFields(body, claudeSpeedField, claudeInferenceGeoField, claudeCacheControlField); err != nil {
			return processingControls{}, err
		}
	}
	extra, err := json.Marshal(extraBody)
	if err != nil {
		return processingControls{}, errors.Wrap(err, "validation failed: encode extra_body")
	}
	nested, err := processingFields(extra, claudeSpeedField, claudeInferenceGeoField, claudeCacheControlField)
	if err != nil {
		return processingControls{}, err
	}
	for field, value := range nested {
		if existing, exists := fields[field]; exists && !sameJSONValue(existing, value) {
			return processingControls{}, adaptor.UnbillableRequestControl(errors.Errorf(
				"validation failed: conflicting %s values at the request root and in extra_body%s", field, fastModeHint(field)))
		}
		if fields == nil {
			fields = map[string]json.RawMessage{}
		}
		fields[field] = value
	}
	requested, err := p.controls(name, fields[claudeSpeedField], fields[claudeInferenceGeoField])
	if err != nil {
		return processingControls{}, err
	}
	if requested.cacheControl, err = cacheControlObject(fields[claudeCacheControlField]); err != nil {
		return processingControls{}, err
	}
	return requested, nil
}

// sameJSONValue reports whether two JSON values are equal apart from their
// formatting and member order. A value that is not JSON equals nothing.
func sameJSONValue(first, second json.RawMessage) bool {
	var a, b any
	if json.Unmarshal(first, &a) != nil || json.Unmarshal(second, &b) != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}

// InboundProcessing returns the processing a Chat Completions or Responses request
// asks for before it is converted, for quota admission that runs first.
// Parameters: c carries the inbound body and the attempt's metadata, name is the
// canonical provider model and extraBody the decoded extension object. Returns:
// the inference speed and location and the root prompt-cache control, all empty
// for a request that conversion refuses.
func InboundProcessing(c *gin.Context, name string, extraBody map[string]any) (speed, inferenceGeo string, cacheControl json.RawMessage) {
	requested, err := requestProcessingPolicy(c).convertedControls(c, name, extraBody)
	if err != nil {
		return "", "", nil
	}
	return requested.speed, requested.inferenceGeo, requested.cacheControl
}

// processingFields returns the root members of body named by names. Parameters:
// body is a raw JSON payload. Returns: the present members, nil when body is not
// one JSON object, or a refusal when a name is repeated or spelled in another
// casing, because the gateway and the provider could then read different values.
func processingFields(body []byte, names ...string) (map[string]json.RawMessage, error) {
	keys, err := common.ScanJSONRootKeys(body)
	if err != nil {
		return nil, nil
	}
	seen := make(map[string]bool, len(names))
	for _, key := range keys {
		index := slices.IndexFunc(names, func(name string) bool { return common.JSONKeyMatches(key, name) })
		if index < 0 {
			continue
		}
		name := names[index]
		if key != name || seen[name] {
			return nil, adaptor.UnbillableRequestControl(errors.Errorf(
				"validation failed: ambiguous Claude %s control; send at most one lowercase %q field%s", name, name, fastModeHint(name)))
		}
		seen[name] = true
	}
	if len(seen) == 0 {
		return nil, nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, errors.Wrap(err, "validation failed: invalid Claude JSON")
	}
	fields := make(map[string]json.RawMessage, len(seen))
	for name := range seen {
		fields[name] = bytes.TrimSpace(root[name])
	}
	return fields, nil
}

// fastModeHint names the feature behind the speed field in a refusal, and
// returns an empty string for every other field.
func fastModeHint(field string) string {
	if field == claudeSpeedField {
		return " (fast mode)"
	}
	return ""
}

// processingValue decodes one control value. Parameters: field names it and raw
// is its JSON value. Returns: an empty string for an absent or null value, the
// string, or a refusal for every other JSON type.
func processingValue(field string, raw json.RawMessage) (string, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", adaptor.UnbillableRequestControl(errors.Wrapf(err, "validation failed: %s must be a string%s", field, fastModeHint(field)))
	}
	return value, nil
}

// pinFallbackSpeeds makes the inference speed of every fallback attempt known.
// Parameters: raw is the value of fallbacks and fast reports whether the request
// itself asks for fast speed, which entries without a speed would inherit.
// Returns: the value to send instead, nil when raw already states what will run,
// or a refusal for an entry that asks for fast speed or a list the provider
// chooses while the request is fast.
func pinFallbackSpeeds(raw json.RawMessage, fast bool) (json.RawMessage, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		if !fast {
			return nil, nil
		}
		return nil, adaptor.UnbillableRequestControl(errors.New("validation failed: Claude fast mode needs an explicit fallbacks list; name the fallback models instead of using \"default\""))
	}
	pinned := false
	for index, entry := range entries {
		fields, err := processingFields(entry, claudeSpeedField)
		if err != nil {
			return nil, errors.Wrapf(err, "fallbacks entry %d", index)
		}
		speed, err := processingValue(claudeSpeedField, fields[claudeSpeedField])
		if err != nil {
			return nil, errors.Wrapf(err, "fallbacks entry %d", index)
		}
		if speed == claudeStandardSpeed || (speed == "" && !fast) {
			continue
		}
		if speed != "" {
			return nil, adaptor.UnbillableRequestControl(errors.New("validation failed: Claude fast mode is not available for fallbacks entries, because the provider does not report their speed; set the entry's speed to \"standard\""))
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(entry, &object); err != nil || object == nil {
			// The provider rejects an entry that is not an object.
			continue
		}
		object[claudeSpeedField] = json.RawMessage(`"` + claudeStandardSpeed + `"`)
		if entries[index], err = encodeClaudeJSON(object); err != nil {
			return nil, err
		}
		pinned = true
	}
	if !pinned {
		return nil, nil
	}
	return encodeClaudeJSON(entries)
}

// encodeClaudeJSON serializes raw JSON parts without HTML escaping, so opaque
// signatures and exact numbers keep their bytes. Parameters: value holds raw
// messages in an object or a list. Returns: the JSON, or an encoding error.
func encodeClaudeJSON(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, errors.Wrap(err, "encode prepared Claude body")
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}
