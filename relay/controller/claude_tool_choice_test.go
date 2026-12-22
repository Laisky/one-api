package controller

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestClaudeParallelToolCallsSetting proves parallel_tool_calls:false of a Chat or a
// Responses request reaches Claude inside every form of tool_choice that has the setting,
// also when the caller sent no tool_choice, and that nothing changes without it.
func TestClaudeParallelToolCallsSetting(t *testing.T) {
	for _, platform := range []claudeWirePlatform{claudeWireFirstParty, claudeWireFoundry, claudeWireBedrock, claudeWireVertexGlobal, claudeWireCompatible} {
		for _, format := range convertedClaudeFormats {
			named := `{"type":"function","function":{"name":"lookup"}}`
			if format.name == "responses" {
				named = `{"type":"function","name":"lookup"}`
			}
			for _, tc := range []struct{ name, choice, want string }{
				{"absent", "", `{"type":"auto"%s}`},
				{"auto", `"auto"`, `{"type":"auto"%s}`},
				{"required", `"required"`, `{"type":"any"%s}`},
				{"named", named, `{"type":"tool","name":"lookup"%s}`},
				{"none", `"none"`, `{"type":"none"}`},
			} {
				t.Run(platform.name+"/"+format.name+"/"+tc.name, func(t *testing.T) {
					send := func(members string) string {
						if tc.choice != "" {
							members += `,"tool_choice":` + tc.choice
						}
						run := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: "claude-opus-4-6", usage: claudeToolsUsage,
							members: `,"tools":[` + convertedFunctionTool(format, "") + `]` + members})
						require.Nil(t, run.apiErr, "%+v", run.apiErr)
						return mustJSON(t, sentClaudeFields(t, run.body)["tool_choice"])
					}
					with := func(setting string) string {
						if tc.name == "none" {
							return tc.want
						}
						return fmt.Sprintf(tc.want, setting)
					}
					require.JSONEq(t, with(`,"disable_parallel_tool_use":true`), send(`,"parallel_tool_calls":false`))
					require.JSONEq(t, with(""), send(`,"parallel_tool_calls":true`))
					require.JSONEq(t, with(""), send(""))
				})
			}
		}
	}
	t.Run("without_tools", func(t *testing.T) {
		for _, format := range convertedClaudeFormats {
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", usage: claudeToolsUsage, members: `,"parallel_tool_calls":false`})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			require.NotContains(t, sentClaudeFields(t, run.body), "tool_choice")
		}
	})
}

// TestToolChoiceNamesAGatewayTool proves a tool_choice with the type of a tool that the
// gateway runs forces that tool under the name the provider knows, for a Claude and for a
// Chat upstream, and that the model may answer once it was called.
func TestToolChoiceNamesAGatewayTool(t *testing.T) {
	compatible := claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}
	const counters = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}`
	for _, choice := range []string{`{"type":"wire-kb.lookup"}`, `{"type":"function","name":"wire-kb.lookup"}`, `{"type":"function","function":{"name":"wire-kb.lookup"}}`} {
		for _, format := range convertedClaudeFormats {
			for _, platform := range []claudeWirePlatform{claudeWireFirstParty, compatible} {
				t.Run(platform.name+"/"+format.name+"/"+choice, func(t *testing.T) {
					calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
					wire := claudeWireCase{platform: platform, format: format, model: "claude-opus-4-6", prepare: admitClaudeMCPAliases("wire-kb.lookup"),
						members: `,"tools":[{"type":"wire-kb.lookup"},` + mustOtherFunction(format) + `],"tool_choice":` + choice,
						replies: []string{claudeContentMessage(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use", claudeToolsUsage),
							claudeContentMessage(`[{"type":"text","text":"done"}]`, "end_turn", claudeToolsUsage)}}
					forced, free := `{"type":"tool","name":"lookup"}`, `{"type":"auto"}`
					if platform.channel == channeltype.OpenAICompatible {
						wire.replies = []string{chatMCPReply(1, "lookup", counters), chatMCPReply(2, "", counters)}
						forced, free = `{"type":"function","function":{"name":"lookup"}}`, `"auto"`
					}
					run := runClaudeWire(t, wire)
					require.Nil(t, run.apiErr, "%+v", run.apiErr)
					require.Len(t, calls.list(), 1)
					require.Len(t, run.rounds, 2)
					require.JSONEq(t, forced, mustJSON(t, sentClaudeFields(t, run.rounds[0].body)["tool_choice"]))
					require.JSONEq(t, free, mustJSON(t, sentClaudeFields(t, run.rounds[1].body)["tool_choice"]))
				})
			}
		}
	}
}

// mustOtherFunction returns a function named other as a format declares it.
func mustOtherFunction(format claudeWireFormat) string {
	if format.name == "responses" {
		return `{"type":"function","name":"other","parameters":{"type":"object"}}`
	}
	return `{"type":"function","function":{"name":"other","parameters":{"type":"object"}}}`
}

// TestAllowedToolsCoverEveryKind proves an allowed_tools choice of a Chat or Responses
// request keeps the tools it names, whoever runs them, with its mode, and hides every
// other one from Claude, and that a choice without a declared tool leaves none.
func TestAllowedToolsCoverEveryKind(t *testing.T) {
	const bash, search = `{"type":"bash_20250124","name":"bash"}`, `{"type":"web_search"}`
	for _, tc := range []struct {
		name, allowed string
		want          []string
	}{
		{"typed", `{"type":"bash_20250124"}`, []string{"bash"}},
		{"search", `{"type":"web_search_preview"}`, []string{"web_search"}},
		{"function", `{"type":"function","name":"lookup"}`, []string{"lookup"}},
		{"gateway", `{"type":"wire-kb.find"}`, []string{"find"}},
		{"two", `{"type":"wire-kb.find"},{"type":"bash_20250124"}`, []string{"bash", "find"}},
		{"none", `{"type":"function","name":"missing"}`, nil},
	} {
		for _, form := range []struct {
			format claudeWireFormat
			// nested tells whether the names stand in a member of their own.
			name   string
			nested bool
		}{{claudeWireFormats[2], "responses", false}, {claudeWireFormats[1], "chat", true}, {claudeWireFormats[1], "chat_flat", false}} {
			t.Run(form.name+"/"+tc.name, func(t *testing.T) {
				function := `{"type":"function","name":"lookup","parameters":{"type":"object"}}`
				if form.format.name == claudeWireFormats[1].name {
					function = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}`
				}
				tools := bash + "," + search + "," + function
				registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "find"})
				if tc.name == "gateway" || tc.name == "two" {
					tools += `,{"type":"wire-kb.find"}`
				}
				choice := `{"type":"allowed_tools","mode":"required","tools":[` + tc.allowed + `]}`
				if form.nested {
					names := regexp.MustCompile(`"name":("\w+")`).ReplaceAllString(tc.allowed, `"function":{"name":$1}`)
					choice = `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[` + names + `]}}`
				}
				run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: form.format, model: "claude-opus-4-6", usage: claudeToolsUsage, prepare: admitClaudeMCPAliases("wire-kb.find", "web_search"),
					members: `,"tools":[` + tools + `],"tool_choice":` + choice})
				require.Nil(t, run.apiErr, "%+v", run.apiErr)
				sent := sentClaudeFields(t, run.rounds[0].body)
				if tc.want == nil {
					require.Empty(t, sent["tools"])
					require.Nil(t, sent["tool_choice"])
					return
				}
				var names []string
				for _, tool := range sent["tools"].([]any) {
					names = append(names, tool.(map[string]any)["name"].(string))
				}
				require.ElementsMatch(t, tc.want, names)
				require.JSONEq(t, `{"type":"any"}`, mustJSON(t, sent["tool_choice"]))
			})
		}
	}
}
