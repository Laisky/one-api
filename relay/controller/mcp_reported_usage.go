package controller

import (
	"bytes"
	"cmp"
	"encoding/json"
	"math"
	"strconv"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// loopReportedUsage sums the usage objects that the provider rounds of one gateway tool
// loop report. The client sees one answer and pays for every round, so the answer states
// the usage of all of them. Billing has its own sum; see mergeUsage.
type loopReportedUsage struct {
	rounds int
	total  map[string]any
}

// add counts the usage object of one more round. Parameters: raw is the object, which may
// be empty or null. Returns: an error when it is no JSON object.
func (u *loopReportedUsage) add(raw json.RawMessage) error {
	u.rounds++
	if len(raw) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var usage map[string]any
	if err := decoder.Decode(&usage); err != nil {
		return errors.Wrap(err, "decode the usage of a tool round")
	}
	u.total, _ = addReportedUsage(u.total, usage).(map[string]any)
	return nil
}

// addReportedUsage adds a later round's value of a usage member to the sum so far.
// Counters add up, also in nested objects and for counters the gateway does not know.
// Lists, such as Claude's iterations, are joined. Everything else describes a round, and
// the last one counts. Parameters: sum and next are decoded JSON values. Returns: the sum.
func addReportedUsage(sum, next any) any {
	switch value := next.(type) {
	case nil:
		return sum
	case map[string]any:
		previous, _ := sum.(map[string]any)
		if previous == nil {
			return value
		}
		for name, member := range value {
			previous[name] = addReportedUsage(previous[name], member)
		}
		return previous
	case []any:
		previous, _ := sum.([]any)
		return append(previous, value...)
	case json.Number:
		previous, ok := sum.(json.Number)
		if !ok {
			return value
		}
		a, aErr := previous.Int64()
		b, bErr := value.Int64()
		if aErr == nil && bErr == nil && (b <= 0 || a <= math.MaxInt64-b) && (b >= 0 || a >= math.MinInt64-b) {
			return json.Number(strconv.FormatInt(a+b, 10))
		}
		x, xErr := previous.Float64()
		y, yErr := value.Float64()
		if total := x + y; xErr == nil && yErr == nil && !math.IsInf(total, 0) {
			return json.Number(strconv.FormatFloat(total, 'g', -1, 64))
		}
	}
	return next
}

// settleRoundEstimate completes the settlement usage of a round that the provider did not
// fully report, before the round joins the others: it counts the prompt when nothing is
// known and adds the output that the answer cannot show. The charge, the consume log and
// the usage told to the client then count the same tokens, and an unreported round is not
// taken for a free one because another round was reported. Parameters: c and meta select
// the channel, modelName is the billed model, usage is the round's settlement usage,
// changed in place when it is an estimate, prompt is the round's admitted input, hold the
// quota reserved so far and started the time of the dispatch.
func settleRoundEstimate(c *gin.Context, meta *metalib.Meta, modelName string, usage *relaymodel.Usage, prompt int, hold int64, started time.Time) {
	if usage == nil || usage.BillingEstimateReason == "" {
		return
	}
	if !hasBillableUsage(usage) {
		usage.PromptTokens, usage.TotalTokens, usage.OutputEstimate = prompt, prompt, relaymodel.OutputWithoutReasoning
	}
	round := *meta
	round.StartTime = started
	settled := settleUnmeasuredOutput(gmw.Ctx(c), &round, modelName, getChannelModelConfigs(c), usage, hold)
	countRoundHiddenOutput(c, settled.hidden)
}

// stateRoundEstimate states the tokens that a round is settled and logged with in its
// answer when the provider did not report them. Parameters: response is the round's
// answer, changed in place, and charged is the round's settlement usage.
func stateRoundEstimate(response *openai.TextResponse, charged *relaymodel.Usage) {
	if response == nil || charged == nil {
		return
	}
	stated := &response.Usage
	if charged.BillingEstimateReason != "" {
		stated.PromptTokens = max(stated.PromptTokens, charged.PromptTokens)
		stated.CompletionTokens = max(stated.CompletionTokens, charged.CompletionTokens)
	}
	stated.PromptTokens = cmp.Or(stated.PromptTokens, charged.PromptTokens)
	stated.CompletionTokens = cmp.Or(stated.CompletionTokens, charged.CompletionTokens)
	stated.TotalTokens = max(stated.TotalTokens, stated.PromptTokens+stated.CompletionTokens)
}

// countChat adds the usage of one Chat round and states the sum so far in its answer,
// which is the final one when the loop ends. Parameters: response is the round's answer,
// changed in place from the second round on. Returns: an encoding error, which leaves the
// round's own usage in place.
func (u *loopReportedUsage) countChat(response *openai.TextResponse) error {
	raw, err := json.Marshal(response.Usage)
	if err != nil {
		return errors.Wrap(err, "encode the usage of a tool round")
	}
	if err := u.add(raw); err != nil || u.rounds < 2 {
		return err
	}
	if raw, err = json.Marshal(u.total); err != nil {
		return errors.Wrap(err, "encode the usage of all tool rounds")
	}
	var usage relaymodel.Usage
	if err := json.Unmarshal(raw, &usage); err != nil {
		return errors.Wrap(err, "decode the usage of all tool rounds")
	}
	response.Usage = usage
	return nil
}

// countClaude does the same for one native Claude round, whose message keeps every other
// member as the provider wrote it. Parameters: response is the round's message, changed in
// place from the second round on. Returns: an encoding error, which leaves the round's own
// usage in place.
func (u *loopReportedUsage) countClaude(response *anthropic.Response) error {
	body := response.Received
	if len(body) == 0 {
		var err error
		if body, err = json.Marshal(response); err != nil {
			return errors.Wrap(err, "encode a Claude tool round")
		}
	}
	var message map[string]json.RawMessage
	if err := json.Unmarshal(body, &message); err != nil {
		return errors.Wrap(err, "decode a Claude tool round")
	}
	if err := u.add(message["usage"]); err != nil || u.rounds < 2 || u.total == nil {
		return err
	}
	usage, err := json.Marshal(u.total)
	if err != nil {
		return errors.Wrap(err, "encode the usage of all tool rounds")
	}
	message["usage"] = usage
	if body, err = encodeClaudeRawJSONObject(message); err != nil {
		return errors.Wrap(err, "encode a Claude tool round")
	}
	response.Received = body
	return nil
}
