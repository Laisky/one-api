package controller

import (
	"context"
	"io"
	"net/http"
	"slices"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// mcpRoundUnanswered is the estimate reason of a round that was sent to the
// provider and never answered.
const mcpRoundUnanswered = "mcp_round_sent_without_answer"

// roundErrorKey tells how the provider answered the latest round with an error that
// states no paid work: roundRefused or roundUncertain. It is empty in every other case.
const (
	roundErrorKey  = "mcp_round_error"
	roundRefused   = "refused"
	roundUncertain = "uncertain"
)

// recordRoundError notes that the provider answered a round with an error and stated no
// paid work, and judges the answer, whose body stays readable, by the rule of a request
// without gateway tools.
func recordRoundError(c *gin.Context, resp *http.Response) {
	verdict := roundUncertain
	if recordAnswerVerdict(c, resp) {
		verdict = roundRefused
	}
	c.Set(roundErrorKey, verdict)
}

// firstRoundFailedAtProvider reports whether the provider answered the first round of a
// gateway loop with an error. The hold of that round then stays with the opening hold,
// and releaseUnpaidLoopHold settles both by one rule. Parameters: c is the request
// context and accumulated the receipts of earlier rounds. Returns: false after a paid
// round, whose failed successor returns its own hold.
func firstRoundFailedAtProvider(c *gin.Context, accumulated *relaymodel.Usage) bool {
	return accumulated == nil && c.GetString(roundErrorKey) != ""
}

// releaseUnpaidLoopHold disposes of the hold of a gateway loop that ended before any paid
// work, by the rules of a request without gateway tools: a proven refusal is refunded, and
// the hold of an uncertain answer is kept. Parameters: ctx bounds the refund, failure is
// what the loop returned, base the opening hold, added the holds of its rounds, tokenID the
// debited token and reason the label of a failure that is not a provider error.
func releaseUnpaidLoopHold(ctx context.Context, c *gin.Context, failure *relaymodel.ErrorWithStatusCode, base, added int64, tokenID int, reason string) {
	hold := base + added
	if added > 0 {
		markPreConsumed(c, hold) // a retry returns what the request holds now
	}
	if refundClaudeAdmission(c, failure, hold, tokenID) {
		return
	}
	if verdict := c.GetString(roundErrorKey); verdict != "" {
		if retainDeepSeekToolAttempt(c, hold, tokenID, upstreamHTTPErrorReason) {
			return
		}
		// The status alone would hide a lost answer or generated output that the
		// provider rejected, and a retry would then refund paid work.
		if verdict == roundRefused {
			c.Set(upstreamClientRejectionKey, true)
		}
		reason = upstreamHTTPErrorReason
	}
	_ = returnPreConsumedQuotaConservative(ctx, c, hold, tokenID, reason)
}

// retainMCPAcceptedUsage returns a copy of prior, the usage of the earlier rounds or nil,
// marked as an estimate: the provider accepted a round of unknown cost, so the settlement
// keeps its hold. reason names the missing evidence unless prior already gives one.
func retainMCPAcceptedUsage(prior *relaymodel.Usage, reason string) *relaymodel.Usage {
	retained := &relaymodel.Usage{}
	if prior != nil {
		*retained = *prior
		if prior.PromptTokensDetails != nil {
			details := *prior.PromptTokensDetails
			retained.PromptTokensDetails = &details
		}
	}
	if retained.BillingEstimateReason == "" {
		retained.BillingEstimateReason = reason
	}
	return retained
}

// dispatchMCPRound sends one prepared round. Parameters: c is the request context,
// provider and meta select the upstream and body is the round. Returns: the
// response, or the dispatch error with a usage that keeps the hold of the round when
// the provider may have received it and done the work.
func dispatchMCPRound(c *gin.Context, provider adaptor.Adaptor, meta *metalib.Meta, body io.Reader) (*http.Response, *relaymodel.Usage, error) {
	// The marker may stem from an earlier round, which says nothing about this one.
	earlier := c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded)
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
	c.Set(roundErrorKey, "")
	resp, err := provider.DoRequest(c, meta, body)
	sent := c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded)
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, earlier || sent)
	if err == nil {
		return resp, nil, nil
	}
	if sent {
		return nil, retainMCPAcceptedUsage(nil, mcpRoundUnanswered), errors.WithStack(err)
	}
	return nil, nil, errors.WithStack(err)
}

// unreadableAnswerCodes are the errors of a success answer that arrived broken, so that
// nothing in it is known. An answer that was read and only states wrong counters is not
// among them: its work is settled for good.
var unreadableAnswerCodes = []any{
	"read_response_body_failed", "unmarshal_response_body_failed", "unexpected_response_format", "parse_chat_response_failed",
	"read_claude_response_failed", "parse_claude_response_failed",
}

// deferFailedFirstRound applies the retry policy of a request without gateway tools to a
// failed first round that states no counters. A round without an answer, or with an error
// inside a success answer, is handed over with its hold. An answer that nobody can read is
// charged by the loop, and another channel may still answer. Parameters: accumulated holds
// the receipts of earlier rounds, usage and failure are the result of this one and hold is
// everything reserved so far. Returns: whether the round was handed over.
func deferFailedFirstRound(c *gin.Context, accumulated, usage *relaymodel.Usage, failure *relaymodel.ErrorWithStatusCode, hold int64) bool {
	if failure == nil || accumulated != nil || usage == nil || hasBillableUsage(usage) {
		return false
	}
	if usage.BillingEstimateReason == mcpRoundUnanswered || failure.FromUpstream {
		markPreConsumed(c, hold)
		return true
	}
	if slices.Contains(unreadableAnswerCodes, failure.Code) {
		allowRetryAfterSettlement(c)
	}
	return false
}
