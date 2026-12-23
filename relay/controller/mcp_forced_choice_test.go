package controller

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestMCPForcedChoiceIsReleasedOnceSatisfied runs gateway tools on a provider that is not
// Claude. A forced tool choice binds the model until it made the call. The next rounds
// state "auto", because forcing the call again would make the caller pay for rounds until
// the limit without an answer. A call of another tool, or one whose arguments fit another
// server's schema, does not satisfy the choice.
func TestMCPForcedChoiceIsReleasedOnceSatisfied(t *testing.T) {
	const (
		usage = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}`
		named = `{"type":"function","function":{"name":"lookup"}}`
	)
	both := []claudeMCPTool{{server: "wire-kb", name: "lookup"}, {server: "wire-kb-2", name: "search"}}
	for _, tc := range []struct {
		name, format, choice string
		calls                []string
		tools                []claudeMCPTool
		want                 []string
	}{
		{"named", "chat", named, []string{"lookup", ""}, both, []string{named, `"auto"`}},
		{"required", "chat", `"required"`, []string{"lookup", ""}, both, []string{`"required"`, `"auto"`}},
		{"released_for_good", "chat", `"required"`, []string{"lookup", "search", ""}, both, []string{`"required"`, `"auto"`, `"auto"`}},
		{"other_tool_first", "chat", named, []string{"search", "lookup", ""}, both, []string{named, named, `"auto"`}},
		{"unforced", "chat", `"auto"`, []string{"lookup", ""}, both, []string{`"auto"`, `"auto"`}},
		{"next_schema", "chat", named, []string{"lookup", "lookup", ""}, []claudeMCPTool{
			{server: "wire-kb-first", name: "lookup", priority: 2, failure: http.StatusBadRequest},
			{server: "wire-kb-next", name: "lookup", priority: 1, schema: `{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`}, both[1]}, []string{named, named, `"auto"`}},
		{"named", "messages", `{"type":"tool","name":"lookup"}`, []string{"lookup", ""}, both, []string{named, `"auto"`}},
		{"any", "messages", `{"type":"any"}`, []string{"lookup", ""}, both, []string{`"required"`, `"auto"`}},
		{"other_tool_first", "messages", `{"type":"tool","name":"lookup"}`, []string{"search", "lookup", ""}, both, []string{named, named, `"auto"`}},
		{"required", "responses", `"required"`, []string{"lookup", ""}, both, []string{`"required"`, `"auto"`}},
	} {
		t.Run(tc.format+"/"+tc.name, func(t *testing.T) {
			registerClaudeMCPTools(t, tc.tools...)
			var format claudeWireFormat
			for _, candidate := range claudeWireFormats {
				if candidate.name == tc.format {
					format = candidate
				}
			}
			tools := `[{"type":"lookup"},{"type":"search"}]`
			if tc.format == "messages" {
				tools = `[{"type":"lookup","name":"lookup"},{"type":"search","name":"search"}]`
			}
			replies := make([]string, 0, len(tc.calls))
			for i, call := range tc.calls {
				replies = append(replies, chatMCPReply(i, call, usage))
			}
			admit := admitClaudeMCPAliases("lookup", "search")
			result := runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: tc.name, channel: channeltype.OpenAICompatible}, format: format, model: "wire-chat",
				members: `,"tools":` + tools + `,"tool_choice":` + tc.choice, replies: replies,
				prepare: func(c *gin.Context, channel *model.Channel) {
					require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{"wire-chat": {Ratio: 1, CompletionRatio: 1}}))
					admit(c, channel)
				}})
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			sent := make([]string, 0, len(result.rounds))
			for _, round := range result.rounds {
				choice, err := json.Marshal(sentClaudeFields(t, round.body)["tool_choice"])
				require.NoError(t, err)
				sent = append(sent, string(choice))
			}
			require.Len(t, sent, len(tc.want), "%v", sent)
			for i := range tc.want {
				require.JSONEq(t, tc.want[i], sent[i], "round %d of %v", i+1, sent)
			}
			require.EqualValues(t, 110*len(tc.want), result.charged)
		})
	}
}
