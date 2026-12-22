package controller

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
)

// A Messages request can define a tool in the middle of a conversation: a tool_addition
// block carries the whole tools entry by value, either in the content of a message or in
// the tool_changes that a compaction block returned. The provider runs and charges such a
// tool like one of the tools array, whatever beta names the request states, so the tool
// policy reads both places. Source (verified 2026-12-22):
// https://platform.claude.com/docs/en/build-with-claude/mid-conversation-system-messages

// claudeDeclaredTool is one tool definition of a Messages request.
type claudeDeclaredTool struct {
	// where names the place of the definition in messages to the caller.
	where string
	// inline marks a definition outside the tools array.
	inline     bool
	definition json.RawMessage
}

// claudeDeclaredTools lists the tool definitions of a Messages request. Parameters: raw
// is the request body. Returns: the entries of tools and then the definitions within the
// messages, of which an exact repetition adds nothing, or a validation error.
func claudeDeclaredTools(raw []byte) ([]claudeDeclaredTool, error) {
	fields, err := scanExactJSONFields(raw, []string{"tools", "messages"})
	if err != nil {
		return nil, errors.Wrap(err, "Claude request")
	}
	var tools []claudeDeclaredTool
	if hasJSONValue(fields["tools"]) {
		var entries []json.RawMessage
		if err := json.Unmarshal(fields["tools"], &entries); err != nil {
			return nil, errors.Wrap(err, "tools must be an array of objects")
		}
		for index, entry := range entries {
			tools = append(tools, claudeDeclaredTool{where: fmt.Sprintf("tools[%d]", index), definition: entry})
		}
	}
	// Most requests define nothing here, and their messages can be large. A JSON escape
	// may spell the member in another way.
	messages := fields["messages"]
	if !bytes.Contains(messages, []byte("definition")) && !bytes.Contains(messages, []byte(`\u`)) {
		return tools, nil
	}
	for index, message := range claudeJSONArray(messages) {
		members, err := scanClaudeObject(message, "content")
		if err != nil {
			return nil, errors.Wrapf(err, "messages[%d]", index)
		}
		for position, block := range claudeJSONArray(members["content"]) {
			where := fmt.Sprintf("messages[%d].content[%d]", index, position)
			members, err := scanClaudeObject(block, "tool", "tool_changes")
			if err != nil {
				return nil, errors.Wrap(err, where)
			}
			additions := []json.RawMessage{block}
			additions = append(additions, claudeJSONArray(members["tool_changes"])...)
			for _, addition := range additions {
				definition, err := claudeInlineDefinition(addition)
				if err != nil {
					return nil, errors.Wrap(err, where)
				}
				if definition != nil && !repeatsClaudeTool(tools, definition) {
					tools = append(tools, claudeDeclaredTool{where: where, inline: true, definition: definition})
				}
			}
		}
	}
	return tools, nil
}

// claudeInlineDefinition reads the definition of a tool_addition. Parameters: addition is
// a content block or an entry of tool_changes. Returns: the tools entry it carries by
// value, nil without one, or an error for an ambiguous object.
func claudeInlineDefinition(addition json.RawMessage) (json.RawMessage, error) {
	members, err := scanClaudeObject(addition, "tool")
	if err != nil {
		return nil, err
	}
	if members, err = scanClaudeObject(members["tool"], "definition"); err != nil || !hasJSONValue(members["definition"]) {
		return nil, err
	}
	return members["definition"], nil
}

// repeatsClaudeTool reports whether a definition was given before. Sending one again
// changes nothing, so it needs no second reservation. Parameters: tools are the earlier
// definitions and definition the next one. Returns: true for the same bytes.
func repeatsClaudeTool(tools []claudeDeclaredTool, definition json.RawMessage) bool {
	for _, tool := range tools {
		if bytes.Equal(tool.definition, definition) {
			return true
		}
	}
	return false
}

// scanClaudeObject reads members of a JSON object like scanExactJSONFields. Parameters:
// raw is any JSON value and fields the exact member names. Returns: the members, none
// for a value that is not an object, or an error for an ambiguous spelling.
func scanClaudeObject(raw json.RawMessage, fields ...string) (map[string]json.RawMessage, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil
	}
	return scanExactJSONFields(raw, fields)
}

// claudeJSONArray returns the elements of raw, or none for another JSON value.
func claudeJSONArray(raw json.RawMessage) []json.RawMessage {
	var entries []json.RawMessage
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '[' || json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	return entries
}

// refuseConvertedInlineTools refuses definitions within the messages where the gateway
// rebuilds them for another format, which has no such block: the model would never see
// the tool. Parameters: c is the request context, raw the request body and plan the
// resolved MCP route. Returns: a validation error, or nil when the upstream gets the
// messages as the caller sent them.
func refuseConvertedInlineTools(c *gin.Context, raw []byte, plan *claudeMCPRoutePlan) error {
	if plan.request == nil && (plan.native != nil || c.GetBool(ctxkey.ClaudeDirectPassthrough)) {
		return nil
	}
	tools, err := claudeDeclaredTools(raw)
	if err != nil {
		return err
	}
	for _, tool := range tools {
		if tool.inline {
			return errors.Errorf("%s defines a tool within the conversation, which the selected channel cannot do; declare it in tools", tool.where)
		}
	}
	return nil
}

// inlineClaudeAdvisors returns the models that advisor tools defined within the messages
// may consult. Parameters: raw is the admitted request body. Returns: their limits.
func inlineClaudeAdvisors(raw []byte) ([]anthropic.RequestedAttempt, error) {
	tools, err := claudeDeclaredTools(raw)
	if err != nil {
		return nil, err
	}
	var advisors []anthropic.RequestedAttempt
	for _, tool := range tools {
		if attempt, ok := anthropic.AdvisorAttempt(tool.definition); ok && tool.inline {
			advisors = append(advisors, attempt)
		}
	}
	return advisors, nil
}
