package controller

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/openai"
)

var allowedExtraBodyKeys = map[string]struct{}{
	"add_generation_prompt":         {},
	"add_special_tokens":            {},
	"allowed_token_ids":             {},
	"bad_words":                     {},
	"cache_salt":                    {},
	"chat_template":                 {},
	"chat_template_kwargs":          {},
	"continue_final_message":        {},
	"documents":                     {},
	"echo":                          {},
	"enable_response_messages":      {},
	"enable_search":                 {},
	"enable_thinking":               {},
	"ignore_eos":                    {},
	"include_stop_str_in_output":    {},
	"kv_transfer_params":            {},
	"length_penalty":                {},
	"media_io_kwargs":               {},
	"min_p":                         {},
	"min_tokens":                    {},
	"mm_processor_kwargs":           {},
	"preserve_thinking":             {},
	"previous_input_messages":       {},
	"priority":                      {},
	"prompt_logprobs":               {},
	"repetition_detection":          {},
	"repetition_penalty":            {},
	"request_id":                    {},
	"return_token_ids":              {},
	"search_options":                {},
	"return_tokens_as_token_ids":    {},
	"skip_special_tokens":           {},
	"spaces_between_special_tokens": {},
	"stop_token_ids":                {},
	"structured_outputs":            {},
	"thinking_budget":               {},
	"top_k":                         {},
	"truncate_prompt_tokens":        {},
	"use_beam_search":               {},
	"vllm_xargs":                    {},
}

// passthroughMergeStats captures non-sensitive diagnostics for controlled passthrough merges.
type passthroughMergeStats struct {
	UnknownPreserved             int
	AllowedRootPreserved         int
	ExtraBodyMerged              int
	ExtraBodySkipped             int
	ExtraBodyRejected            int
	UnsupportedParametersRemoved int
}

// mergeControlledPassthroughJSON merges allowlisted passthrough fields from the
// raw request into an updated payload without letting nested extra_body override
// explicit top-level request fields.
func mergeControlledPassthroughJSON(original, updated []byte, allowUnknown bool, omit ...string) ([]byte, passthroughMergeStats, bool, error) {
	if len(updated) == 0 {
		return original, passthroughMergeStats{}, false, nil
	}

	updatedMap, err := unmarshalJSONMap(updated)
	if err != nil {
		return nil, passthroughMergeStats{}, false, errors.Wrap(err, "unmarshal updated payload")
	}

	originalMap, err := unmarshalJSONMap(original)
	if err != nil {
		originalMap = map[string]json.RawMessage{}
	}
	stats, changed, err := mergeControlledPassthrough(originalMap, updatedMap, allowUnknown, omit...)
	if err != nil {
		return nil, stats, false, err
	}
	if !changed {
		return updated, stats, false, nil
	}
	merged, err := json.Marshal(updatedMap)
	if err != nil {
		return nil, stats, false, errors.Wrap(err, "marshal merged payload")
	}
	return merged, stats, !bytes.Equal(updated, merged), nil
}

// mergeControlledPassthrough is mergeControlledPassthroughJSON for decoded payloads. It
// changes both maps in place, leaves the result in updatedMap and reports whether that
// one changed.
func mergeControlledPassthrough(originalMap, updatedMap map[string]json.RawMessage, allowUnknown bool, omit ...string) (stats passthroughMergeStats, changed bool, err error) {
	// Go's typed decoders accept any case-folded spelling of extra_body, so the
	// raw maps must apply the same allowlisted merge to that spelling instead of
	// preserving it verbatim as an unknown field.
	if err := canonicalizeExtraBodyKey(originalMap); err != nil {
		return stats, false, errors.Wrap(err, "canonicalize original extra_body")
	}
	if err := canonicalizeExtraBodyKey(updatedMap); err != nil {
		return stats, false, errors.Wrap(err, "canonicalize updated extra_body")
	}

	var filteredFields map[string]struct{}
	if allowUnknown {
		filteredFields = collectFilteredChatFields(originalMap, updatedMap)
	}

	// Capture typed defaults before removing the transport-only extra_body key.
	combinedExtraBody, rejected := collectCombinedExtraBody(originalMap, updatedMap)
	stats.ExtraBodyRejected += rejected
	if _, ok := updatedMap[extraBodyKey]; ok {
		delete(updatedMap, extraBodyKey)
		changed = true
	}

	if allowUnknown {
		for key, value := range originalMap {
			_, filtered := filteredFields[key]
			if key == extraBodyKey || isAllowedExtraBodyKey(key) || filtered || isNonCanonicalChatFieldSpelling(key) {
				continue
			}
			if _, exists := updatedMap[key]; exists {
				continue
			}
			updatedMap[key] = value
			stats.UnknownPreserved++
			changed = true
		}
	}

	for key, value := range originalMap {
		_, filtered := filteredFields[key]
		if !isAllowedExtraBodyKey(key) || filtered || isNonCanonicalChatFieldSpelling(key) {
			continue
		}
		if _, exists := updatedMap[key]; exists {
			continue
		}
		updatedMap[key] = value
		stats.AllowedRootPreserved++
		changed = true
	}

	for key, value := range combinedExtraBody {
		// An extension must not resurrect an explicit protocol field that the
		// converter deliberately removed from this chat payload.
		if _, filtered := filteredFields[key]; filtered {
			stats.ExtraBodySkipped++
			continue
		}
		if !isAllowedExtraBodyKey(key) {
			stats.ExtraBodyRejected++
			continue
		}
		if existing, exists := updatedMap[key]; exists {
			if key == "chat_template_kwargs" {
				if merged, added := mergeChatTemplateDefaults(existing, value); added {
					updatedMap[key] = merged
					stats.ExtraBodyMerged++
					changed = true
					continue
				}
			}
			stats.ExtraBodySkipped++
			continue
		}
		updatedMap[key] = value
		stats.ExtraBodyMerged++
		changed = true
	}

	// This is the final wire object, after model mapping, conversion and raw
	// extension merging. Filtering earlier alone lets passthrough resurrect
	// parameters that the actual upstream model rejects.
	if removed := openai.NormalizeModelRequestParameters(updatedMap); len(removed) > 0 {
		stats.UnsupportedParametersRemoved = len(removed)
		changed = true
	}

	for _, key := range omit {
		if _, exists := updatedMap[key]; exists {
			delete(updatedMap, key)
			stats.UnsupportedParametersRemoved++
			changed = true
		}
	}
	return stats, changed, nil
}

// collectCombinedExtraBody merges raw and typed extra_body maps, prioritizing raw
// request values so explicit caller settings win over server-added defaults.
func collectCombinedExtraBody(originalMap, updatedMap map[string]json.RawMessage) (map[string]json.RawMessage, int) {
	combined := map[string]json.RawMessage{}
	rejected := 0
	invalidObjectReported := false

	for index, source := range []map[string]json.RawMessage{originalMap, updatedMap} {
		rawExtra, ok := source["extra_body"]
		if !ok || len(rawExtra) == 0 {
			continue
		}

		// The raw and typed payload may retain the same malformed transport
		// field. Diagnose it once, while still merging genuinely new defaults.
		if index > 0 && bytes.Equal(bytes.TrimSpace(rawExtra), bytes.TrimSpace(originalMap["extra_body"])) {
			continue
		}

		extraBody, ok := decodeRawMessageMap(rawExtra)
		if !ok {
			// Original and converted forms represent one rejected field, even
			// when a converter changed its malformed value.
			if !invalidObjectReported {
				rejected++
				invalidObjectReported = true
			}
			continue
		}

		for key, value := range extraBody {
			normalizedKey := strings.TrimSpace(key)
			if normalizedKey == "" {
				rejected++
				continue
			}
			if existing, exists := combined[normalizedKey]; exists {
				if normalizedKey == "chat_template_kwargs" {
					if merged, added := mergeChatTemplateDefaults(existing, value); added {
						combined[normalizedKey] = merged
					}
				}
				continue
			}
			combined[normalizedKey] = value
		}
	}

	return combined, rejected
}

// decodeRawMessageMap unmarshals a raw JSON object into a RawMessage map.
func decodeRawMessageMap(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}

	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, false
	}

	return data, true
}

// isAllowedExtraBodyKey reports whether a passthrough key is explicitly allowed.
func isAllowedExtraBodyKey(key string) bool {
	_, ok := allowedExtraBodyKeys[strings.ToLower(strings.TrimSpace(key))]
	return ok
}

// unmarshalJSONMap decodes a JSON object into a raw-message map.
func unmarshalJSONMap(payload []byte) (map[string]json.RawMessage, error) {
	if len(payload) == 0 {
		return map[string]json.RawMessage{}, nil
	}

	var out map[string]json.RawMessage
	if err := json.Unmarshal(payload, &out); err != nil {
		return nil, errors.Wrap(err, "unmarshal json map")
	}

	if out == nil {
		return map[string]json.RawMessage{}, nil
	}

	return out, nil
}
