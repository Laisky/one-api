package controller

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/tooling"
)

const (
	// webSearchOptionsKey asks for a web search in the Chat format of OpenAI, and
	// enableSearchKey in that of Alibaba Model Studio.
	webSearchOptionsKey = "web_search_options"
	enableSearchKey     = "enable_search"
)

// applyAttemptFields makes a serialized provider request state what the attempt was
// admitted with: its web search in the provider's own field, its content review and its
// choice of models.
// Parameters: meta identifies the attempt and body is the request. Returns: the request
// to send.
func applyAttemptFields(meta *metalib.Meta, body []byte) ([]byte, error) {
	body, err := applySearchFields(meta, body)
	if err != nil {
		return nil, err
	}
	if body, err = applySafetyCheck(meta, body); err != nil {
		return nil, err
	}
	return applyModelChoice(meta, body)
}

// applySearchFields states the web search of a Chat request as the provider reads it.
// Alibaba Model Studio has enable_search instead of web_search_options, and iFlytek's
// Spark models search on every request that does not switch the search off, although a
// caller who did not ask for it has not agreed to its cost. Other requests are returned
// unchanged. Sources read on 2026-12-22:
// https://www.alibabacloud.com/help/en/model-studio/web-search and
// https://www.xfyun.cn/doc/spark/HTTP%E8%B0%83%E7%94%A8%E6%96%87%E6%A1%A3.html
// Parameters: meta identifies the attempt and body is the request.
func applySearchFields(meta *metalib.Meta, body []byte) ([]byte, error) {
	if meta == nil || (meta.ChannelType != channeltype.AliBailian && meta.ChannelType != channeltype.XunfeiV2) {
		return body, nil
	}
	root, err := unmarshalJSONMap(body)
	if err != nil {
		return nil, errors.Wrap(err, "read the provider request")
	}
	if len(root["messages"]) == 0 {
		return body, nil // not a Chat request
	}
	options := strings.TrimSpace(string(root[webSearchOptionsKey]))
	requested := options != "" && options != "null"
	delete(root, webSearchOptionsKey)
	switch {
	case meta.ChannelType == channeltype.AliBailian:
		if !requested {
			return body, nil
		}
		root[enableSearchKey] = json.RawMessage("true")
	default:
		if !requested && !sparkSearchesByDefault(meta.ActualModelName) {
			return body, nil
		}
		var tools []json.RawMessage
		if raw := root["tools"]; len(raw) > 0 && json.Unmarshal(raw, &tools) != nil {
			return body, nil // the provider refuses it
		}
		if slices.ContainsFunc(tools, isWebSearchTool) {
			return body, nil // the caller's own setting, which was admitted
		}
		setting, err := json.Marshal(map[string]any{"type": tooling.BuiltinWebSearch, tooling.BuiltinWebSearch: map[string]bool{"enable": requested}})
		if err != nil {
			return nil, errors.Wrap(err, "encode the web search setting")
		}
		if root["tools"], err = json.Marshal(append(tools, setting)); err != nil {
			return nil, errors.Wrap(err, "encode the tools")
		}
	}
	encoded, err := json.Marshal(root)
	return encoded, errors.Wrap(err, "encode the provider request")
}

// isWebSearchTool reports whether an entry of a tools list is the provider's web search.
// Parameters: raw is the entry.
func isWebSearchTool(raw json.RawMessage) bool {
	var tool struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &tool) == nil && tool.Type == tooling.BuiltinWebSearch
}

// sparkSearchesByDefault reports whether iFlytek's HTTP API searches for a model unless
// the request says no: Pro, Max and 4.0 Ultra. Lite cannot search, and the X models
// search only when asked to. Parameters: model is the provider model name.
func sparkSearchesByDefault(model string) bool {
	model = strings.ToLower(model)
	return strings.HasPrefix(model, "general") || model == "pro-128k" || model == "max-32k" || model == "4.0ultra"
}
