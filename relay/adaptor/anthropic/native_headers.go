package anthropic

import (
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/model"
)

// copyClaudeProtocolHeaders preserves open-ended Anthropic protocol fields after
// filtering gateway credentials and hop-by-hop headers. Parameters: destination
// receives independent header values; source is caller-owned. Returns: the
// sanitized caller headers for version and beta normalization.
func copyClaudeProtocolHeaders(destination, source http.Header) http.Header {
	headers := adaptor.ForwardableRequestHeaders(source)
	for key, values := range headers {
		if strings.HasPrefix(strings.ToLower(key), "anthropic-") {
			destination[key] = append([]string(nil), values...)
		}
	}
	return headers
}

// longContextBeta turns on the 1M-token context window of the models that have it as an
// option.
const longContextBeta = "context-1m"

// surchargedLongContextModels lists the models whose requests over 200,000 tokens cost
// more, so the beta changes their price. Later models have the window at one price.
var surchargedLongContextModels = []string{"claude-sonnet-4", "claude-sonnet-4-0", "claude-sonnet-4-5"}

// RefuseSurchargedLongContext refuses the beta that raises the price of long prompts, for a
// cloud platform whose price list does not state that price. Parameters: beta is a requested beta
// name and name the provider model. Returns: a refusal (HTTP 400) that names the beta, or
// nil when it does not change the price of the model.
func RefuseSurchargedLongContext(beta, name string) error {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(beta)), longContextBeta) ||
		!slices.ContainsFunc(surchargedLongContextModels, func(id string) bool { return model.SameProviderModel(name, id) }) {
		return nil
	}
	return errors.WithStack(adaptor.UnbillableRequestControl(errors.Errorf(
		"anthropic-beta %q is not supported: it changes the price of long prompts to %s; use a later model, which has the window at one price", beta, name)))
}

// RequestedBetas returns the beta names a request to a platform other than the Claude API
// needs: those of the caller's anthropic-beta headers, and the one of the thinking
// controls that the gateway found in the body. Parameters: c is the request context and
// may be nil. Returns: the names in lower case and in order, each of them once.
func RequestedBetas(c *gin.Context) []string {
	if c == nil {
		return nil
	}
	var betas []string
	if c.Request != nil {
		betas = append(betas, adaptor.ForwardableRequestHeaders(c.Request.Header).Values("anthropic-beta")...)
	}
	if c.GetBool(ctxkey.ClaudeThinkingBindingControlsEnabled) {
		betas = append(betas, AnthropicBetaThinkingBindingControls)
	}
	return mergeAnthropicBetaHeaders(betas)
}

// CopyClaudeResponseHeaders forwards correlation, retry and Anthropic rate-limit
// metadata, excluding cookies, credentials, arbitrary and hop-by-hop fields.
// Parameters: destination is the downstream header map; source is upstream.
// Returns: nothing; every selected value is independently copied.
func CopyClaudeResponseHeaders(destination, source http.Header) {
	for key, values := range adaptor.ForwardableRequestHeaders(source) {
		lower := strings.ToLower(key)
		if lower == "apim-request-id" || lower == "request-id" || lower == "x-request-id" || lower == "retry-after" || strings.HasPrefix(lower, "anthropic-ratelimit-") {
			destination[key] = append([]string(nil), values...)
		}
	}
}
