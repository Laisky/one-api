// Package toolnamesafe sanitizes tool/function identifiers so chat completion
// payloads pass strict provider validators that require `^[a-zA-Z0-9_-]+$`
// (OpenAI, DeepSeek, Anthropic). The package keeps a per-request reverse map
// on the gin context so response handlers can restore the original
// client-facing names before they reach the caller, preserving round-trip
// transparency for MCP-namespaced tools (e.g. `server.tool`, `a/b`).
package toolnamesafe

import (
	"encoding/hex"
	"hash/fnv"
	"regexp"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/model"
)

// MaxToolNameLen is the upper bound enforced by DeepSeek (and OpenAI-compatible
// validators) on `tools[].function.name` and related identifier fields.
const MaxToolNameLen = 64

// disallowedToolNameChar matches any character outside DeepSeek's accepted
// `^[a-zA-Z0-9_-]+$` pattern.
var disallowedToolNameChar = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// SanitizeToolName rewrites name into a DeepSeek-compatible identifier by
// replacing every disallowed character with `_` and clamping the result to
// MaxToolNameLen bytes. It returns the sanitized value and whether it differs
// from the input. An empty input is returned unchanged.
func SanitizeToolName(name string) (sanitized string, changed bool) {
	if name == "" {
		return name, false
	}
	cleaned := disallowedToolNameChar.ReplaceAllString(name, "_")
	if len(cleaned) > MaxToolNameLen {
		cleaned = cleaned[:MaxToolNameLen]
	}
	return cleaned, cleaned != name
}

// collisionSuffix derives a stable 8-character hexadecimal suffix from the
// original name, used to break ties when two different originals collapse to
// the same sanitized base.
func collisionSuffix(original string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(original))
	var buf [4]byte
	sum := h.Sum32()
	buf[0] = byte(sum >> 24)
	buf[1] = byte(sum >> 16)
	buf[2] = byte(sum >> 8)
	buf[3] = byte(sum)
	return hex.EncodeToString(buf[:])
}

// applyCollisionSuffix appends a deterministic suffix derived from original so
// the final identifier remains unique even after multiple collisions, while
// staying within MaxToolNameLen bytes.
func applyCollisionSuffix(base, original string) string {
	suffix := "_" + collisionSuffix(original)
	maxBase := MaxToolNameLen - len(suffix)
	if maxBase < 0 {
		maxBase = 0
	}
	if len(base) > maxBase {
		base = base[:maxBase]
	}
	return base + suffix
}

// ReserveClaudeToolNames reserves already valid function names in the expanded
// source catalog before conversion. Pass the original declarations, never an
// already sanitized request. A new local slot can also displace a provisional
// alias from the first, unexpanded conversion.
func ReserveClaudeToolNames(c *gin.Context, tools []model.ClaudeTool) {
	names, _ := getOrInitToolNameMap(c)
	for _, tool := range tools {
		if name, changed := SanitizeToolName(tool.Name); name != "" && !changed {
			names[name] = name
		}
	}
	c.Set(ctxkey.ToolNameSanitizeMap, names)
}

// SanitizeRequestToolNames rewrites tool/function identifiers across a chat
// completion request so the payload passes DeepSeek's regex validator. The
// reverse map (sanitized → original) is stashed on c under
// ctxkey.ToolNameSanitizeMap whenever at least one name is rewritten, so
// downstream response handlers can restore originals before forwarding to the
// client. It returns the number of rewritten identifiers.
//
// The function mutates the following locations in-place when needed:
//   - request.Tools[i].Function.Name and .Custom.Name
//   - request.ToolChoice (object form of a function, a custom tool or allowed_tools)
//   - request.Messages[i].ToolCalls[j].Function.Name and .Custom.Name
//   - request.Messages[i].Name (legacy `function`-role name field)
//
// SanitizeRequestToolNames is safe to call multiple times; it merges into any
// pre-existing map stored on c.
func SanitizeRequestToolNames(c *gin.Context, request *model.GeneralOpenAIRequest) int {
	if request == nil {
		return 0
	}

	revMap, _ := getOrInitToolNameMap(c)
	rewrites := 0

	register := func(original string) string {
		if original == "" {
			return original
		}
		sanitized, changed := SanitizeToolName(original)
		if !changed {
			return original
		}
		if existing, ok := revMap[sanitized]; ok && existing != original {
			sanitized = applyCollisionSuffix(sanitized, original)
		}
		revMap[sanitized] = original
		rewrites++
		return sanitized
	}

	// tools[].function.name and tools[].custom.name
	for i := range request.Tools {
		for _, name := range toolNames(&request.Tools[i]) {
			*name = register(*name)
		}
	}

	// tool_choice when expressed as an object with target tool names.
	if choice, ok := request.ToolChoice.(map[string]any); ok {
		renameToolChoice(choice, register)
	}

	// messages[].tool_calls[] names and legacy messages[].name on role=function/tool.
	for i := range request.Messages {
		msg := &request.Messages[i]
		for j := range msg.ToolCalls {
			for _, name := range toolNames(&msg.ToolCalls[j]) {
				*name = register(*name)
			}
		}
		if msg.Name != nil && *msg.Name != "" {
			renamed := register(*msg.Name)
			msg.Name = &renamed
		}
	}

	if rewrites > 0 {
		c.Set(ctxkey.ToolNameSanitizeMap, revMap)
	}
	return rewrites
}

// toolNames returns the places that hold the name of a function or custom tool.
// Parameters: tool is a tool definition or call. Returns: pointers into tool.
func toolNames(tool *model.Tool) []*string {
	var names []*string
	if tool.Function != nil {
		names = append(names, &tool.Function.Name)
	}
	if tool.Custom != nil {
		names = append(names, &tool.Custom.Name)
	}
	return names
}

// renameToolChoice renames the function and custom tools an object tool_choice
// refers to, including those listed by allowed_tools, in Chat's nested form and with
// the fields beside the type. Parameters: choice is the decoded object, which is
// changed in place, and rename returns the new name.
func renameToolChoice(choice map[string]any, rename func(string) string) {
	kind, _ := choice["type"].(string)
	switch kind {
	case "", "function", "tool", "custom":
		if name, ok := choice["name"].(string); ok {
			choice["name"] = rename(name)
		}
	}
	for _, field := range []string{"function", "custom", "allowed_tools"} {
		if nested, ok := choice[field].(map[string]any); ok {
			renameToolChoice(nested, rename)
		}
	}
	tools, _ := choice["tools"].([]any)
	for _, tool := range tools {
		if target, ok := tool.(map[string]any); ok {
			renameToolChoice(target, rename)
		}
	}
}

// RestoreToolCallNames walks a slice of tool-call entries (as found on
// `choices[].message.tool_calls` or streamed deltas) and restores any
// previously-sanitized function and custom tool names from the per-request map. It returns
// true when at least one identifier was rewritten back to its original form,
// allowing callers that emit raw upstream JSON to detect when they must
// re-marshal a chunk before forwarding.
func RestoreToolCallNames(c *gin.Context, toolCalls []model.Tool) bool {
	if len(toolCalls) == 0 {
		return false
	}
	mp, ok := lookupToolNameMap(c)
	if !ok {
		return false
	}
	changed := false
	for i := range toolCalls {
		for _, name := range toolNames(&toolCalls[i]) {
			if original, found := mp[*name]; found && original != *name {
				*name = original
				changed = true
			}
		}
	}
	return changed
}

// RestoreToolName looks up the original client-provided name for a sanitized
// identifier. It returns the input unchanged when no map exists or no entry
// matches.
func RestoreToolName(c *gin.Context, sanitized string) string {
	if sanitized == "" {
		return sanitized
	}
	mp, ok := lookupToolNameMap(c)
	if !ok {
		return sanitized
	}
	if orig, found := mp[sanitized]; found {
		return orig
	}
	return sanitized
}

// getOrInitToolNameMap fetches the per-request rename table from c, creating
// it on demand. The second return value reports whether a pre-existing map was
// found.
func getOrInitToolNameMap(c *gin.Context) (map[string]string, bool) {
	if c == nil {
		return map[string]string{}, false
	}
	if raw, exists := c.Get(ctxkey.ToolNameSanitizeMap); exists {
		if mp, ok := raw.(map[string]string); ok {
			return mp, true
		}
	}
	return map[string]string{}, false
}

// lookupToolNameMap returns the rename table when one has been published on c.
func lookupToolNameMap(c *gin.Context) (map[string]string, bool) {
	if c == nil {
		return nil, false
	}
	raw, exists := c.Get(ctxkey.ToolNameSanitizeMap)
	if !exists {
		return nil, false
	}
	mp, ok := raw.(map[string]string)
	if !ok || len(mp) == 0 {
		return nil, false
	}
	return mp, true
}
