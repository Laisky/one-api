package controller

import (
	"context"
	"io"
	"net/http"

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

// roundErrorStatusKey holds the HTTP status of the provider error that answered the
// latest round without a receipt of paid work.
const roundErrorStatusKey = "mcp_round_error_status"

// recordRoundError notes that the provider answered a round with an error and stated no
// paid work. Parameters: c is the request context and status the HTTP status. It returns
// nothing.
func recordRoundError(c *gin.Context, status int) { c.Set(roundErrorStatusKey, status) }

// firstRoundFailedAtProvider reports whether the provider answered the first round of a
// gateway loop with an error. The hold of that round then stays with the opening hold,
// and releaseUnpaidLoopHold settles both by one rule. Parameters: c is the request
// context and accumulated the receipts of earlier rounds. Returns: false after a paid
// round, whose failed successor returns its own hold.
func firstRoundFailedAtProvider(c *gin.Context, accumulated *relaymodel.Usage) bool {
	return accumulated == nil && c.GetInt(roundErrorStatusKey) != 0
}

// releaseUnpaidLoopHold disposes of the hold of a gateway loop that ended before any paid
// work, by the rules of a request without gateway tools: the hold of an answer that
// proves a refusal is refunded, and the hold of an uncertain one is kept. Parameters: ctx
// bounds the refund, c is the request context, failure what the loop returned, base the
// opening hold and added the holds of its rounds, tokenID the debited token and reason
// the label of a failure that is not a provider error. It returns nothing.
func releaseUnpaidLoopHold(ctx context.Context, c *gin.Context, failure *relaymodel.ErrorWithStatusCode, base, added int64, tokenID int, reason string) {
	hold := base + added
	if added > 0 {
		markPreConsumed(c, hold) // a retry returns what the request holds now
	}
	if refundClaudeAdmission(c, failure, hold, tokenID) {
		return
	}
	if status := c.GetInt(roundErrorStatusKey); status != 0 {
		if retainDeepSeekToolAttempt(c, hold, tokenID, upstreamHTTPErrorReason) {
			return
		}
		recordUpstreamClientRejection(c, status)
		reason = upstreamHTTPErrorReason
	}
	_ = returnPreConsumedQuotaConservative(ctx, c, hold, tokenID, reason)
}

// retainMCPAcceptedUsage preserves valid evidence for an accepted but uncertain round.
// Parameters: prior is the last verified receipt and reason labels missing evidence.
// Returns: an independent usage value retaining established counters and quote floor;
// the existing estimate policy retains actual reservations without inventing a charge.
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
	c.Set(roundErrorStatusKey, 0)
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

// deferUnansweredFirstRound hands the hold of a first round that got no answer to
// the shared retry policy, which refunds it when another channel takes over and
// keeps it otherwise. Parameters: c is the request context, accumulated the receipts
// of earlier rounds, usage the result of this one and hold everything reserved so
// far. Returns: whether the round was handed over, which only a round without
// earlier receipts is.
func deferUnansweredFirstRound(c *gin.Context, accumulated, usage *relaymodel.Usage, hold int64) bool {
	if accumulated != nil || usage == nil || usage.BillingEstimateReason != mcpRoundUnanswered {
		return false
	}
	markPreConsumed(c, hold)
	return true
}
