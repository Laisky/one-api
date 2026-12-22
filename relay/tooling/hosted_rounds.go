package tooling

import (
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// hostedToolRoundsKey stores the *HostedToolReceipt of the finished turns of a
// gateway tool loop on the request context.
const hostedToolRoundsKey = "hosted_tool_rounds"

// ResetHostedTools drops the tool plan and the finished turns of an abandoned attempt,
// so that a retry on another channel charges its own work only. Parameters: c is the
// request context. Returns: nothing.
func ResetHostedTools(c *gin.Context) {
	c.Set(chatToolPlanKey, (*chatToolPlan)(nil))
	c.Set(hostedToolRoundsKey, (*HostedToolReceipt)(nil))
}

// StartHostedToolRounds begins the turns of a gateway tool loop. They are rendered
// from the typed request, so a search switched on by another body field does not run.
// Parameters: c is the request context. Returns: nothing.
func StartHostedToolRounds(c *gin.Context) {
	c.Set(hostedToolRoundsKey, (*HostedToolReceipt)(nil))
	raw, _ := c.Get(chatToolPlanKey)
	if plan, _ := raw.(*chatToolPlan); plan != nil {
		plan.uses = slices.DeleteFunc(plan.uses, func(use chatToolUse) bool { return use.inBody })
	}
}

// FinishHostedToolRound keeps the provider-hosted tool work of one turn of a gateway
// tool loop. The response handlers count the searches of one response only, so
// without this the next turn would replace them. Call it after each turn's response
// was read; ApplyBuiltinToolCharges settles all turns. Parameters: c and meta are the
// request's. Returns: nothing.
func FinishHostedToolRound(c *gin.Context, meta *metalib.Meta) {
	if c == nil || meta == nil || deepseekcompat.UsesDeepSeekToolReceiptContract(meta) {
		return
	}
	counts := map[string]int{}
	if raw, ok := c.Get(ctxkey.WebSearchCallCount); ok {
		counts[BuiltinWebSearch] = toInt(raw)
		c.Set(ctxkey.WebSearchCallCount, 0)
	}
	receipt := reconcileHostedReceipt(c, meta, counts)
	receipt.addCall(BuiltinWebSearch, int64(counts[BuiltinWebSearch]))
	// A search model's implied call is recorded once per request unless it is moved.
	if raw, ok := c.Get(ctxkey.ToolInvocationCounts); ok {
		recorded := map[string]int{}
		mergeToolCounts(recorded, raw)
		for name, count := range recorded {
			if strings.HasPrefix(name, BuiltinWebSearchPreview) {
				receipt.addCall(name, int64(count))
				delete(recorded, name)
			}
		}
		c.Set(ctxkey.ToolInvocationCounts, recorded)
	}
	if finished := finishedHostedRounds(c); finished != nil {
		receipt.Merge(*finished)
	}
	c.Set(hostedToolRoundsKey, &receipt)
}

// finishedHostedRounds returns the work kept by FinishHostedToolRound. Parameters: c
// is the request context. Returns: the receipt, or nil outside a gateway tool loop.
func finishedHostedRounds(c *gin.Context) *HostedToolReceipt {
	raw, _ := c.Get(hostedToolRoundsKey)
	receipt, _ := raw.(*HostedToolReceipt)
	return receipt
}
