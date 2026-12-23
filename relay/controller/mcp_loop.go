package controller

import (
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/mcp"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// defaultMCPToolRounds limits the provider rounds of one request when the operator
// configures no limit.
const defaultMCPToolRounds = 10

// mcpToolLoop runs the provider rounds of a request whose tools one-api runs itself.
// Every round is quoted and reserved before it is sent, its usage joins the usage of
// the earlier rounds, and the tool calls of its answer run before the next round.
type mcpToolLoop struct {
	c        *gin.Context
	meta     *metalib.Meta
	registry *mcpToolRegistry
	base     int64             // opening hold of the request
	added    int64             // holds of the rounds
	usage    *relaymodel.Usage // work of the finished rounds
	reported loopReportedUsage
	executed map[string]struct{} // IDs of the calls that ran
	summary  *model.ToolUsageSummary
	// failedReason and mergeReason label the estimate of a round whose answer failed or
	// whose usage does not add up.
	failedReason, mergeReason string
	// explainsFailures gives the model the error of a failed call as its result. The
	// request fails with callFailedCode otherwise, and also when explaining fails.
	explainsFailures bool
	callFailedCode   string
}

// mcpRound is one prepared provider request with the size that its reservation covers.
type mcpRound struct {
	body                           []byte
	model                          string // billed model
	promptTokens, maxOutput, count int
}

// mcpToolCall is a tool call of a provider answer that the gateway runs. Arguments is
// a decoded object or its encoded form.
type mcpToolCall struct {
	ID, Name  string
	Arguments any
}

// mcpRoundFormat is the wire format of the provider rounds of a loop. It holds the
// request, which reply and offerSchema change for the next round, and the last answer.
type mcpRoundFormat interface {
	// prepare returns the next round, or the refusal of a request that cannot be sent.
	prepare() (mcpRound, *relaymodel.ErrorWithStatusCode)
	// send sends round and reads the answer. Returns: the usage of the round, and the
	// failure. A failure with a usage is paid work.
	send(round mcpRound) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode)
	// settle completes usage, that of round started at started, before it joins the
	// earlier rounds. usage may be nil.
	settle(round mcpRound, usage *relaymodel.Usage, started time.Time)
	// calls returns the calls that the gateway runs for the last answer, whose completed
	// usage is given, or none when that answer goes to the client.
	calls(usage *relaymodel.Usage) ([]mcpToolCall, *relaymodel.ErrorWithStatusCode)
	// offerSchema declares the called tool with the schema of the next server.
	offerSchema(mismatch *mcpToolSchemaMismatchError) error
	// reply adds the last answer and the results of its calls to the request. Returns:
	// whether the provider has to answer again.
	reply(calls []mcpToolCall, results []relaymodel.Message) bool
}

// newMCPToolLoop returns a loop without any round. Parameters: c and meta identify the
// attempt, registry holds the tools the gateway runs and hold is the opening reservation.
func newMCPToolLoop(c *gin.Context, meta *metalib.Meta, registry *mcpToolRegistry, hold int64) *mcpToolLoop {
	return &mcpToolLoop{
		c: c, meta: meta, registry: registry, base: hold, executed: map[string]struct{}{},
		summary: &model.ToolUsageSummary{Counts: map[string]int{}, CostByTool: map[string]int64{}},
	}
}

// run runs rounds of format until an answer goes to the client. Returns: true with the
// last answer of format as the reply, false when the limit of rounds is reached, or the
// failure that ends the request.
func (l *mcpToolLoop) run(format mcpRoundFormat) (bool, *relaymodel.ErrorWithStatusCode) {
	lg := gmw.GetLogger(l.c)
	limit := config.MCPMaxToolRounds
	if limit <= 0 {
		limit = defaultMCPToolRounds
	}
	for index := range limit {
		usage, failure := l.runRound(format, index == 0)
		if failure != nil {
			return false, failure
		}
		calls, failure := format.calls(usage)
		if failure != nil || len(calls) == 0 {
			return failure == nil, failure
		}
		paid := l.summary.TotalCost
		results, err := l.runCalls(calls)
		// Calls that ran are paid for even when a later one of the turn failed.
		l.usage = applyMCPToolCostDelta(l.usage, l.summary.TotalCost-paid)
		var mismatch *mcpToolSchemaMismatchError
		if errors.As(err, &mismatch) {
			l.registry.selectedIndex[mismatch.ToolName] = mismatch.CandidateIndex
			if err := format.offerSchema(mismatch); err != nil {
				return false, openai.ErrorWrapper(err, "mcp_tool_rebuild_failed", http.StatusInternalServerError)
			}
			delete(l.executed, mismatch.CallID)
			lg.Debug("mcp tool arguments need the schema of the next server",
				zap.String("tool", mismatch.ToolName), zap.Int("candidate_index", mismatch.CandidateIndex))
			continue
		}
		if err != nil {
			return false, openai.ErrorWrapper(err, l.callFailedCode, http.StatusInternalServerError)
		}
		if !format.reply(calls, results) {
			return true, nil
		}
		lg.Debug("mcp tool round completed", zap.Int("round", index+1))
	}
	return false, nil
}

// runRound reserves, sends and settles the next round of format. Parameters: first marks
// the round that the opening hold covers. Returns: the usage of the round, which is
// already part of the loop's, or the failure that ends the request.
func (l *mcpToolLoop) runRound(format mcpRoundFormat, first bool) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	round, failure := format.prepare()
	if failure != nil {
		return nil, failure
	}
	reserved, failure := l.fund(round, first)
	if failure != nil {
		return nil, failure
	}
	l.addHold(reserved)
	started := time.Now().UTC()
	usage, failure := format.send(round)
	if deferFailedFirstRound(l.c, l.usage, usage, failure, l.base+l.added) {
		return nil, failure
	}
	format.settle(round, usage, started)
	keepRoundsApart(l.c, l.meta, l.usage, usage, round.model)
	if failure != nil && usage == nil {
		if !firstRoundFailedAtProvider(l.c, l.usage) && reserved > 0 {
			billing.ReturnPreConsumedQuota(gmw.Ctx(l.c), reserved, l.meta.TokenId)
			l.addHold(-reserved)
		}
		return nil, failure
	}
	merged, err := mergeUsage(l.usage, usage)
	if err == nil {
		l.usage = merged
	}
	// Accepted work keeps the hold of its round when its usage is not reliable.
	if failure != nil {
		l.usage = retainMCPAcceptedUsage(l.usage, l.failedReason)
		return nil, failure
	}
	if err != nil {
		l.usage = retainMCPAcceptedUsage(l.usage, l.mergeReason)
		return nil, openai.ErrorWrapper(err, "invalid_mcp_usage", http.StatusBadGateway)
	}
	return usage, nil
}

// addHold changes the holds of the rounds by quota and records the hold of the request
// as its provisional cost.
func (l *mcpToolLoop) addHold(quota int64) {
	if quota == 0 {
		return
	}
	l.added += quota
	recordRequestCost(l.c, l.base+l.added)
}

// fund quotes and reserves round. The opening hold covers the tokens of the first one;
// every later round funds its own prompt and output, also after a changed tool schema.
// Returns: the newly held quota, or the refusal.
func (l *mcpToolLoop) fund(round mcpRound, first bool) (int64, *relaymodel.ErrorWithStatusCode) {
	quote, total, tiered, err := quoteMCPRound(l.c, l.meta, round.model, round, l.usage)
	if err == nil {
		// Whichever model answers this round must be covered.
		quote, err = dearestChoiceQuote(l.c, l.meta, quote, func(name string, _, _ float64) (int64, error) {
			other, otherTotal, _, err := quoteMCPRound(l.c, l.meta, name, round, l.usage)
			total = max(total, otherTotal)
			return other, err
		})
	}
	if err != nil {
		return 0, openai.ErrorWrapper(err, "invalid_mcp_tier_quote", http.StatusBadRequest)
	}
	var credit int64
	if first {
		// A separate provider-tool allowance must remain available for tools.
		tools := withClaudeToolAllowance(l.c, l.c.GetInt64(ctxkey.ResponseFallbackToolAllowanceQuota))
		credit = max(l.base-tools, 0)
	}
	delta, failure := reserveMCPRoundQuota(l.c, l.meta, quote, total, l.base, l.added, credit)
	if !tiered && failure != nil && failure.StatusCode == http.StatusForbidden {
		failure.Code = "pre_consume_mcp_round_failed"
		if l.c.GetBool(ctxkey.ClaudeDirectPassthrough) {
			failure.Code = "pre_consume_tool_search_round_failed"
		}
	}
	return delta, failure
}

// runCalls runs calls in order, each ID once per request, and adds them to the summary.
// Returns: a result message for every call that is new, or the error that ends the turn,
// which is a *mcpToolSchemaMismatchError when the provider has to call the tool again.
func (l *mcpToolLoop) runCalls(calls []mcpToolCall) ([]relaymodel.Message, error) {
	lg := gmw.GetLogger(l.c)
	results := make([]relaymodel.Message, 0, len(calls))
	for _, call := range calls {
		id := strings.TrimSpace(call.ID)
		if _, ran := l.executed[id]; ran {
			continue
		}
		if id != "" {
			l.executed[id] = struct{}{}
		}
		answer := func(content string) {
			results = append(results, relaymodel.Message{Role: "tool", ToolCallId: call.ID, Content: content})
		}
		name := l.registry.catalogName(call.Name)
		key := strings.ToLower(name)
		if !l.registry.limits.take(key) {
			lg.Debug("mcp tool call skipped: the caller's limit is used up", zap.String("tool", name))
			answer(toolCallLimitReached)
			continue
		}
		arguments, err := parseToolArguments(call.Arguments)
		if err != nil {
			return nil, errors.Wrap(err, "parse tool arguments")
		}
		selected, result, err := callMCPToolWithFallback(l.c, l.registry, key, arguments, id)
		var uncertain *mcp.ToolExecutionUncertainError
		if err == nil || errors.As(err, &uncertain) {
			// A tool that ran, or may have run, is paid for whatever becomes of its result.
			recordMCPToolUsage(l.summary, selected, name)
		} else {
			l.registry.limits.release(key)
		}
		if err != nil {
			var mismatch *mcpToolSchemaMismatchError
			// A tool that only a tool search declares has no schema to replace.
			if !l.explainsFailures || (len(l.registry.toolNameByIndex) > 0 && errors.As(err, &mismatch)) {
				return nil, errors.Wrapf(err, "call mcp tool %q with fallback", name)
			}
			lg.Warn("MCP tool call failed in tool search loop", zap.String("tool", call.Name), zap.Error(err))
			answer(`{"error": ` + marshalStringJSON(err.Error()) + `}`)
			continue
		}
		message, err := buildToolResultMessage(call.ID, result)
		if err != nil {
			if !l.explainsFailures {
				return nil, errors.Wrap(err, "build tool result message")
			}
			// Never fall back to the raw envelope, which is not meant for the model.
			message.Content = `{"error": "failed to project tool result"}`
		}
		results = append(results, message)
		lg.Debug("mcp tool call completed", zap.String("tool", name),
			zap.Int("server_id", selected.ServerID), zap.String("server_label", selected.ServerLabel))
	}
	return results, nil
}

// calledTools returns the names of calls.
func calledTools(calls []mcpToolCall) []string {
	names := make([]string, len(calls))
	for index, call := range calls {
		names[index] = call.Name
	}
	return names
}

// failedMCPRound reads the error answer resp of a round. Returns: its usage when the
// provider reports paid work, else nil, and the error.
func failedMCPRound(c *gin.Context, meta *metalib.Meta, provider adaptor.Adaptor, resp *http.Response) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	paid := paidUpstreamErrorUsage(c, meta, provider, resp)
	if paid == nil {
		recordRoundError(c, resp)
	}
	return paid, RelayErrorHandlerWithContext(c, resp)
}
