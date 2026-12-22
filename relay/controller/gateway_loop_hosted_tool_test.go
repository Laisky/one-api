package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGatewayToolLoopChargesHostedTools proves that provider-hosted searches are
// charged in every turn of a gateway tool loop, not only in the last one.
func TestGatewayToolLoopChargesHostedTools(t *testing.T) {
	const (
		price  = int64(700)
		call   = `{"id":"fc_%d","type":"function_call","status":"completed","call_id":"call_%d","name":"docs_lookup","arguments":"{}"}`
		search = `{"id":"ws_%d","type":"web_search_call","status":"completed","action":{"type":"search"}},`
	)
	first := fmt.Sprintf(search, 1) + fmt.Sprintf(call, 1, 1)
	second := fmt.Sprintf(search, 2) + fmt.Sprintf(search, 3) + fmt.Sprintf(call, 2, 2)
	for name, tc := range map[string]struct {
		rounds   []string
		searches int64
		executed int64
	}{
		"each_turn":  {rounds: []string{first, second, fmt.Sprintf(search, 4) + streamedMessage}, searches: 4, executed: 2},
		"first_turn": {rounds: []string{first, streamedMessage}, searches: 1, executed: 1},
		"last_turn":  {rounds: []string{fmt.Sprintf(call, 1, 1), fmt.Sprintf(search, 4) + streamedMessage}, searches: 1, executed: 1},
	} {
		for path, request := range map[string]struct{ served, tools string }{
			"/v1/chat/completions": {"docs_lookup", `[{"type":"docs_lookup"},{"type":"web_search"}]`},
			"/v1/messages":         {"web_fetch_20250910", `[{"type":"web_fetch_20250910","name":"web_fetch"},{"type":"web_search_20250305","name":"web_search"}]`},
		} {
			t.Run(name+path, func(t *testing.T) {
				ensureResponseFallbackFixtures(t)
				_, executed := heliumMCPRegisterNamedProbe(t, request.served, nil)
				require.NoError(t, model.DB.Model(&model.MCPServer{}).Where("name = ?", "gemini4-claude-mcp").
					Update("tool_pricing", model.MCPToolPricingMap{request.served: {QuotaPerCall: price}}).Error)
				rounds := make([]string, 0, len(tc.rounds))
				for index, output := range tc.rounds {
					rounds = append(rounds, hostedCompleted(fmt.Sprintf("resp_%d", index), strings.ReplaceAll(output, "docs_lookup", request.served), ""))
				}
				// The Claude admission runs before the gateway takes over the tool.
				tooling := &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"web_fetch": {QuotaPerCall: 1}}}
				run := runHostedHTTP(t, hostedHTTPOptions{Path: path, Body: hostedHTTPBody(path, request.tools, false), Rounds: rounds, Tooling: tooling})
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.EqualValues(t, len(rounds), run.Calls)
				require.EqualValues(t, tc.executed, executed.Load())
				require.Equal(t, int64(len(rounds))*hostedTokenCost+tc.executed*price+tc.searches*5000, run.Charge)
			})
		}
	}
}
