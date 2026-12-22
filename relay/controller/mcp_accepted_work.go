package controller

import (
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
