package anthropic

import "strings"

// IsClaudeHaiku55 reports whether name is the published native Haiku 5.5 ID.
// It ignores casing and surrounding whitespace, but never guesses cloud aliases.
func IsClaudeHaiku55(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "claude-haiku-5-5")
}

// haiku55Controls are the documented controls of Haiku 5.5, which can still disable its
// thinking and be forced to call a tool.
// Sources (verified 2026-10-08):
//   - https://platform.claude.com/docs/en/models/haiku-5-5/migration-guide
//   - https://platform.claude.com/docs/en/build-with-claude/effort
var haiku55Controls = modelControls{
	label:       "Haiku 5.5",
	modes:       map[string]string{"adaptive": "adaptive", "enabled": "adaptive", "disabled": "disabled"},
	effort:      "medium",
	steady:      "disabled",
	steadyName:  "disabled Haiku thinking",
	forcedTools: true,
}
