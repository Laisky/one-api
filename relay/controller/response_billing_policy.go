package controller

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/tooling"
)

// toolBillingUnsupportedCode is the client error code for a tool whose charge the
// gateway cannot determine.
const toolBillingUnsupportedCode = "tool_billing_not_supported"

// validateNativeResponseToolBilling admits local tools, tools that cost only
// tokens and hosted tools with an implemented billing path. Unknown tool types
// must not silently acquire paid upstream execution when a provider adds a
// feature. Parameters: tools are the declared tools. Returns: nil or a
// client-facing error. It knows no channel, so admitNativeResponseTools
// additionally checks the whitelist and prices before quota is reserved.
func validateNativeResponseToolBilling(tools []openai.ResponseAPITool) error {
	for _, tool := range tools {
		kind := strings.ToLower(strings.TrimSpace(tool.Type))
		if kind == "namespace" {
			if err := validateLocalResponseNamespace(tool); err != nil {
				return err
			}
			continue
		}
		if len(tool.Tools) > 0 {
			return errors.New("native Responses children require a namespace billing path")
		}

		if kind == "tool_search" {
			if tool.Execution != "client" {
				return errors.New("native Responses tool_search requires explicit client execution; hosted search has no supported billing path")
			}
			continue
		}
		if kind == "" && tool.Function != nil {
			continue
		}
		if class, _ := tooling.ClassifyResponseTool(kind); class == tooling.ResponseToolUnknown {
			return errors.Errorf("native Responses tool %q has no supported billing path", tool.Type)
		}
	}
	return nil
}

// admitNativeResponseTools decides whether a channel may run the tools of a
// native Responses request, on every transport and before quota is reserved.
// Parameters: ctx carries request correlation, source supplies the whitelist and
// prices, modelName is the provider's model, tools are the declared tools, and raw
// is the same array as the caller sent it, empty when unavailable; it holds the
// container settings the typed form drops. Returns: an empty code and nil, or the
// client error code and reason of the refusal.
func admitNativeResponseTools(ctx context.Context, source tooling.HostedToolPolicy, modelName string, tools []openai.ResponseAPITool, raw json.RawMessage) (string, error) {
	if err := validateNativeResponseToolBilling(tools); err != nil {
		return toolBillingUnsupportedCode, err
	}
	types := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Type != "" {
			types = append(types, tool.Type)
		}
	}
	if err := tooling.AdmitHostedTools(ctx, source, modelName, types); err != nil {
		return builtinToolAdmissionErrorCode(err), errors.Wrap(err, "admit Responses tools")
	}
	if _, err := tooling.HostedToolKeys(raw); err != nil {
		return toolBillingUnsupportedCode, errors.Wrap(err, "price Responses tools")
	}
	return "", nil
}

// requestedResponseTools returns the tools array of the request body. Parameters:
// c holds the buffered body. Returns: the raw array, nil when the body is
// unavailable or not a JSON object and the typed request is authoritative.
func requestedResponseTools(c *gin.Context) json.RawMessage {
	body, err := common.GetRequestBody(c)
	if err != nil {
		return nil
	}
	var root struct {
		Tools json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		return nil
	}
	return root.Tools
}

// maxTurnsRootKey is xAI's limit on the rounds in which it runs its own tools.
const maxTurnsRootKey = "max_turns"

// nativeResponseRootDenied lists reviewed typed fields that are never forwarded
// to a provider. The parameter key is a root request key. It returns true for
// any spelling of "background": background execution has no durable terminal
// settlement (#483), so normalizeResponseAPIRawBody always strips the flag. It
// also returns true for "conversation": resolveNativeConversation diverts the
// owner's gateway conversation to the hydrating fallback and rejects every other
// selector, so the provider must never receive a conversation ID (only empty
// selectors reach the wire builder, and those name nothing).
func nativeResponseRootDenied(key string) bool {
	return openai.IsResponseBackgroundKey(key) || key == "conversation"
}

// nativeResponseRootAllowed is an explicit protocol admission manifest. New
// typed fields require review instead of automatically enabling paid features.
// Provider extensions still use the shared controlled extra_body policy.
// Reviewed but denied fields live in nativeResponseRootDenied instead.
func nativeResponseRootAllowed(key string) bool {
	switch key {
	case "thinking", "output_config", "input", "model", "extra_body",
		"include", "instructions", "max_output_tokens",
		"max_tool_calls", // limits the paid tool calls of the request
		maxTurnsRootKey,  // limits the rounds of xAI's own tools; other providers never receive it
		"metadata", "parallel_tool_calls", "previous_response_id", "prompt",
		promptCacheOptionsRootKey, // sanitized or removed by normalizeNativeOpenAIControls
		promptCacheKeyRootKey,     // replaced by the tenant-scoped typed value in syncResponsePromptCacheKey
		"reasoning", "service_tier", "store", "stream", "temperature", "text",
		"tool_choice", "tools", "top_p", "top_logprobs", "truncation", "user":
		// top_logprobs is a documented Responses field, handled by the final
		// model-parameter policy even though it is not represented in the DTO.
		return true
	default:
		return isAllowedExtraBodyKey(key)
	}
}

// validateLocalResponseNamespace admits a bounded group of named client-side
// function/custom definitions and returns a billing error for every other child.
func validateLocalResponseNamespace(group openai.ResponseAPITool) error {
	if !validResponseNamespaceName(group.Name) || len(group.Tools) == 0 || len(group.Tools) > openai.MaxResponseNamespaceTools {
		return errors.New("native Responses namespace billing requires a name and bounded nonempty local tools")
	}
	for _, child := range group.Tools {
		kind := strings.ToLower(strings.TrimSpace(child.Type))
		name := child.Name
		if child.Function != nil && child.Function.Name != "" {
			name = child.Function.Name
		}
		if (kind != "function" && kind != "custom") || !validResponseNamespaceName(name) || len(child.Tools) > 0 {
			return errors.Errorf("native Responses namespace child %q has no supported local billing path", child.Type)
		}
	}
	return nil
}

// validResponseNamespaceName checks the documented local tool identifier shape
// without changing historical flat-tool admission. It returns true for a short
// nonempty ASCII identifier containing letters, digits, underscores or hyphens.
func validResponseNamespaceName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for _, c := range name {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// builtinToolAdmissionErrorCode preserves ordinary allowlist failures while
// exposing unsupported paid receipts through the existing capability error code.
func builtinToolAdmissionErrorCode(err error) string {
	if errors.Is(err, tooling.ErrBuiltinToolBillingUnsupported) {
		return toolBillingUnsupportedCode
	}
	return "tool_not_allowed"
}
