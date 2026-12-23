package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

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

// claudeDeclarations is what the tool policy reads from the body of a Messages request.
type claudeDeclarations struct {
	tools []claudeDeclaredTool
	// mcpServers and container give the model provider-run tools without a definition.
	mcpServers, container json.RawMessage
}

// readClaudeDeclarations reads the capabilities that a raw Messages request declares, or
// returns a validation error. Its tools are the entries of tools and then the definitions
// within the messages, of which an exact repetition adds nothing.
func readClaudeDeclarations(raw []byte) (claudeDeclarations, error) {
	fields, err := scanExactJSONFields(raw, []string{"mcp_servers", "container", "tools", "messages"})
	if err != nil {
		return claudeDeclarations{}, errors.Wrap(err, "Claude request")
	}
	declared := claudeDeclarations{mcpServers: fields["mcp_servers"], container: fields["container"]}
	if hasJSONValue(fields["tools"]) {
		var entries []json.RawMessage
		if err := json.Unmarshal(fields["tools"], &entries); err != nil {
			return claudeDeclarations{}, errors.Wrap(err, "tools must be an array of objects")
		}
		for index, entry := range entries {
			declared.tools = append(declared.tools, claudeDeclaredTool{where: fmt.Sprintf("tools[%d]", index), definition: entry})
		}
	}
	if mayDefineClaudeTool(fields["messages"]) {
		err = declared.addInlineTools(fields["messages"])
	}
	return declared, err
}

// mayDefineClaudeTool reports whether raw can hold a definition outside the tools array.
// Most requests hold none, and their messages can be large. A JSON escape may spell the
// member in another way.
func mayDefineClaudeTool(raw []byte) bool {
	return bytes.Contains(raw, []byte("definition")) || bytes.Contains(raw, []byte(`\u`))
}

// addInlineTools adds the definitions within the raw messages array, or returns a
// validation error for an ambiguous one.
func (d *claudeDeclarations) addInlineTools(messages json.RawMessage) error {
	for index, message := range claudeJSONArray(messages) {
		members, err := scanClaudeObject(message, "content")
		if err != nil {
			return errors.Wrapf(err, "messages[%d]", index)
		}
		for position, block := range claudeJSONArray(members["content"]) {
			where := fmt.Sprintf("messages[%d].content[%d]", index, position)
			members, err := scanClaudeObject(block, "tool", "tool_changes")
			if err != nil {
				return errors.Wrap(err, where)
			}
			for _, addition := range append([]json.RawMessage{block}, claudeJSONArray(members["tool_changes"])...) {
				definition, err := claudeInlineDefinition(addition)
				if err != nil {
					return errors.Wrap(err, where)
				}
				repeats := func(tool claudeDeclaredTool) bool { return bytes.Equal(tool.definition, definition) }
				if definition != nil && !slices.ContainsFunc(d.tools, repeats) {
					d.tools = append(d.tools, claudeDeclaredTool{where: where, inline: true, definition: definition})
				}
			}
		}
	}
	return nil
}

// claudeInlineDefinition returns the tools entry that addition, a content block or an
// entry of tool_changes, carries by value: nil without one, or an error for an ambiguous
// object.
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

// scanClaudeObject is scanExactJSONFields for any JSON value: one that is not an object
// has no members.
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

// refuseConvertedInlineTools refuses a definition within the messages where the gateway
// rebuilds them for another format, which has no such block: the model would never see
// the tool. plan is the resolved MCP route.
func refuseConvertedInlineTools(c *gin.Context, tools []claudeDeclaredTool, plan *claudeMCPRoutePlan) error {
	if plan.request == nil && (plan.native != nil || c.GetBool(ctxkey.ClaudeDirectPassthrough)) {
		return nil
	}
	for _, tool := range tools {
		if tool.inline {
			return errors.Errorf("%s defines a tool within the conversation, which the selected channel cannot do; declare it in tools", tool.where)
		}
	}
	return nil
}

// inlineClaudeAdvisors returns the models, with their limits, that advisor tools defined
// within the messages of an admitted raw request may consult.
func inlineClaudeAdvisors(raw []byte) ([]anthropic.RequestedAttempt, error) {
	if !mayDefineClaudeTool(raw) {
		return nil, nil
	}
	declared, err := readClaudeDeclarations(raw)
	if err != nil {
		return nil, err
	}
	var advisors []anthropic.RequestedAttempt
	for _, tool := range declared.tools {
		if attempt, ok := anthropic.AdvisorAttempt(tool.definition); ok && tool.inline {
			advisors = append(advisors, attempt)
		}
	}
	return advisors, nil
}
