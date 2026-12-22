package vertexai

import (
	"regexp"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/model"
)

// Vertex AI takes Claude's beta names in the anthropic-beta header, as the Claude API
// does, but reads only the first of several headers. It does not offer every beta.
// Sources (verified 2026-12-22):
//   - https://platform.claude.com/docs/en/api/beta-headers#beta-features-on-other-platforms
//   - https://platform.claude.com/docs/en/build-with-claude/claude-models-on-google-cloud/google-managed#features-not-supported
//   - https://platform.claude.com/docs/en/build-with-claude/fast-mode
//   - https://cloud.google.com/model-garden/partner-models/pricing

// betaDate matches the release date at the end of a beta name.
var betaDate = regexp.MustCompile(`-\d{4}-?\d{2}-?\d{2}$`)

// longContextBeta turns on the 1M-token context window of the models that have it as an
// option.
const longContextBeta = "context-1m"

// surchargedLongContextModels lists the models whose requests over 200,000 tokens cost
// more, so the beta changes their price. Later models have the window at one price.
var surchargedLongContextModels = []string{"claude-sonnet-4", "claude-sonnet-4-5"}

// refusedBetas maps the betas that Vertex AI does not offer, without their dates, to the
// reason given to the caller.
var refusedBetas = map[string]string{
	"fast-mode":            `Vertex AI serves fast inference without it; send "speed":"fast" alone`,
	"code-execution":       "Vertex AI has no code execution tool",
	"web-fetch":            "Vertex AI has no web fetch tool",
	"advisor-tool":         "Vertex AI has no advisor tool",
	"mcp-client":           "Vertex AI has no MCP connector",
	"mcp-tunnels":          "Vertex AI has no MCP connector",
	"files-api":            "Vertex AI has no Files API",
	"skills":               "Vertex AI has no Agent Skills",
	"server-side-fallback": "Vertex AI has no server-side fallback",
	"message-batches":      "Vertex AI has no Message Batches API",
	"message-threads":      "Vertex AI has no message threads",
	"inline-tools":         "Vertex AI has no inline tools; mid-conversation-tool-changes-2026-07-01 changes declared tools",
	"managed-agents":       "Vertex AI has no Managed Agents",
	"agent-memory":         "Vertex AI has no Managed Agents",
}

// effectlessBetas lists the names that change nothing on Vertex AI, without their dates.
// The features are generally available there (prompt caching and its one-hour duration,
// tool search) or concern the credentials of the Claude API, which the gateway replaces.
// Coding clients send these names with every request, so they are left out instead of
// refused: Vertex AI answers a name it does not know with an error.
var effectlessBetas = []string{"oauth", "prompt-caching", "prompt-caching-scope", "extended-cache-ttl", "redact-thinking", "advanced-tool-use"}

// BetaHeader returns the value of the one anthropic-beta header Vertex AI reads. Names
// that the gateway does not know are forwarded, because Vertex AI refuses the ones it
// does not know itself, without charge. A capability that costs extra also needs a
// declaration in the body, which the tool policy admits. Parameters: c is the request
// context and name the provider model. Returns: the value, "" for no header, or a
// refusal (HTTP 400) naming a beta that Vertex AI does not offer or that changes a price.
func BetaHeader(c *gin.Context, name string) (string, error) {
	var forwarded []string
	for _, beta := range anthropic.RequestedBetas(c) {
		feature := betaDate.ReplaceAllString(beta, "")
		if reason, refused := refusedBetas[feature]; refused {
			return "", errors.WithStack(adaptor.UnbillableRequestControl(errors.Errorf("anthropic-beta %q is not supported: %s", beta, reason)))
		}
		if feature == longContextBeta && slices.ContainsFunc(surchargedLongContextModels, func(id string) bool { return model.SameProviderModel(name, id) }) {
			return "", errors.WithStack(adaptor.UnbillableRequestControl(errors.Errorf(
				"anthropic-beta %q is not supported: it changes the price of long prompts to %s; use a later model, which has the window at one price", beta, name)))
		}
		if !slices.Contains(effectlessBetas, feature) {
			forwarded = append(forwarded, beta)
		}
	}
	return strings.Join(forwarded, ","), nil
}
