package controller

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestRefusedLoopRoundIsSettledLikeAPlainRequest proves a provider error in the first
// round of a gateway tool loop has the outcome of the same error without gateway tools:
// a refusal is refunded with the same label, and a server error keeps the reservation
// until another channel takes over. An error in a later round leaves the earlier rounds
// and calls paid.
func TestRefusedLoopRoundIsSettledLikeAPlainRequest(t *testing.T) {
	const alias, call = "wire-kb.lookup", int64(700)
	for _, provider := range []struct {
		platform claudeWirePlatform
		model    string
		first    string
		// cost is the price of the first round.
		cost int64
	}{
		{claudeWireFirstParty, "claude-opus-5-5", claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use"), claudeWireOpus55Quota},
		{claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}, "wire-chat",
			chatMCPReply(1, "lookup", `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}`), 110},
	} {
		admit := admitClaudeMCPAliases(alias)
		for _, format := range claudeWireFormats {
			tools := `,"tools":[{"type":"` + alias + `"}]`
			if format.name == claudeWireFormats[0].name {
				tools = `,"tools":[{"type":"` + alias + `","name":"lookup"}]`
			}
			run := func(t *testing.T, members string, replies ...string) claudeWireResult {
				t.Helper()
				return runClaudeWire(t, claudeWireCase{platform: provider.platform, format: format, model: provider.model, members: members, replies: replies,
					prepare: func(c *gin.Context, channel *model.Channel) {
						require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{"wire-chat": {Ratio: 1, CompletionRatio: 1}}))
						admit(c, channel)
					}})
			}
			const failure = `{"type":"error","error":{"type":"provider_error","message":"no answer today"}}`
			for _, tc := range []struct {
				name, reply string
				status      int
			}{
				{"refused", claudeWireRefused + failure, http.StatusBadRequest},
				{"failed", claudeWireFailed + failure, http.StatusInternalServerError},
			} {
				t.Run(provider.platform.name+"/"+format.name+"/"+tc.name, func(t *testing.T) {
					settle := func(result claudeWireResult) model.Log {
						SettleTerminalRetainedReservation(result.c) // no other channel is left
						drainCriticalTasks(t)
						return mcpRoundConsumeLog(t, result)
					}
					plain := run(t, "", tc.reply)
					plainLog := settle(plain)
					registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: call}})
					if tc.status != http.StatusBadRequest {
						retried := run(t, tools, tc.reply)
						ResetPerAttemptBillingForRetry(retried.c.Request.Context(), retried.c)
						drainCriticalTasks(t)
						require.Equal(t, claudeWireBalance, reloadUserQuota(t), "the retry returns the hold")
					}
					loop := run(t, tools, tc.reply)
					loopLog := settle(loop)
					for _, result := range []claudeWireResult{plain, loop} {
						require.NotNil(t, result.apiErr)
						require.Equal(t, tc.status, result.apiErr.StatusCode)
						require.Contains(t, result.apiErr.Message, "no answer today")
						require.EqualValues(t, 1, result.calls)
						require.Positive(t, result.held)
					}
					require.Equal(t, plainLog.Content, loopLog.Content)
					if tc.status == http.StatusBadRequest {
						require.Equal(t, "refunded: upstream_http_error", loopLog.Content)
						require.Zero(t, plain.charged)
						require.Zero(t, loop.charged)
						require.Zero(t, loopLog.Quota)
						return
					}
					require.Equal(t, plain.held, plain.charged)
					require.Equal(t, loop.held, loop.charged)
					require.Positive(t, loopLog.Quota)
				})
				t.Run(provider.platform.name+"/"+format.name+"/later_"+tc.name, func(t *testing.T) {
					registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: call}})
					result := run(t, tools, provider.first, tc.reply)
					require.NotNil(t, result.apiErr)
					require.Equal(t, tc.status, result.apiErr.StatusCode)
					require.Len(t, result.rounds, 2)
					require.InDelta(t, provider.cost+call, result.charged, 1)
					require.GreaterOrEqual(t, result.charged, provider.cost+call)
				})
			}
		}
	}
}
