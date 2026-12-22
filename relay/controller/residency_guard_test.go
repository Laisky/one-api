package controller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
)

// surchargedLiterals are the structs that price work, with the field that carries
// the regional surcharge into them.
var surchargedLiterals = map[string]string{
	"ComputeInput":       "ResidencyMultiplier",
	"QuotaTrackerParams": "ResidencyMultiplier",
	"HostedToolPolicy":   "Residency",
}

// surchargedElsewhere lists the functions whose literal receives the surcharge in
// another way.
var surchargedElsewhere = map[string]string{
	"relay/controller/ocr_pricing.go:tokenQuota":                       "its group ratio is billedGroup.Ratio",
	"relay/controller/gemini_speech_billing.go:loadGeminiSpeechPrices": "its group ratio is billedGroup.Ratio",
	"controller/live_admission.go:liveSessionPricing":                  "assigned at the end of the function",
	"relay/tooling/hosted_tools.go:hostedToolPolicyFor":                "set in the next statement, for a known route",
	"relay/tooling/google_tools.go:AdmitGoogleTools":                   "its prices come from hostedToolPolicyFor and contain the surcharge",
}

// withResidency explains a reader that passes the plain group ratio on to a pricing
// struct, which surchargedLiterals checks.
const withResidency = "passes it to ComputeInput with ResidencyMultiplier"

// rawGroupReaders lists the functions that may read the group ratio itself. All
// other code multiplies prices by billedGroupFor(c, meta).Ratio.
var rawGroupReaders = map[string]string{
	"relay/controller/billed_group.go:billedGroupFor":                           "the shared price factor",
	"relay/meta/relay_meta.go:GetByContext":                                     "copies request values",
	"relay/controller/native_nano_tariff.go:validateNativeNanoImageTariff":      "only asks whether the group is free",
	"relay/controller/response_billing.go:preConsumeResponseAPIQuota":           "scales the quote by ProcessingAdmissionFactor",
	"relay/controller/response_billing.go:quoteResponseAPI":                     "scales the quote by ProcessingAdmissionFactor",
	"controller/realtime.go:relayRealtimeAttempt":                               withResidency,
	"controller/live_admission.go:newLiveAdmission":                             withResidency,
	"controller/realtime_call.go:openRealtimeCall":                              withResidency,
	"relay/controller/text.go:RelayTextHelper":                                  withResidency,
	"relay/controller/claude_messages.go:RelayClaudeMessagesHelper":             withResidency,
	"relay/controller/claude_messages_billing.go:preConsumeClaudeMessagesQuota": withResidency,
	"relay/controller/claude_messages_billing.go:quoteClaudeMessages":           withResidency,
	"relay/controller/decisions_billing.go:resolveDecisionsTariff":              withResidency,
	"relay/controller/mcp_helpers.go:quoteMCPRound":                             withResidency,
	"relay/controller/mcp_helpers.go:quoteMCPTierRoundQuota":                    withResidency,
	"relay/controller/mcp_orchestrator.go:executeChatMCPToolLoop":               withResidency,
	"relay/controller/response.go:RelayResponseAPIHelper":                       withResidency,
	"relay/controller/response_fallback.go:relayResponseAPIThroughChat":         withResidency,
	"relay/controller/response_tier_admission.go:quoteResponseTierAdmission":    withResidency,
	"relay/controller/response_ws.go:maybeHandleResponseAPIWebSocket":           withResidency,
	"relay/controller/response_ws_tier_policy.go:newResponseWSTierFunding":      withResidency,
}

// setsField reports whether a composite literal names field. Parameters: literal is
// the struct literal.
func setsField(literal *ast.CompositeLit, field string) bool {
	for _, element := range literal.Elts {
		if pair, ok := element.(*ast.KeyValueExpr); ok {
			if name, ok := pair.Key.(*ast.Ident); ok && name.Name == field {
				return true
			}
		}
	}
	return false
}

// typeName returns the unqualified name of a literal's type. Parameters: expr is
// the type expression.
func typeName(expr ast.Expr) string {
	switch typed := expr.(type) {
	case *ast.SelectorExpr:
		return typed.Sel.Name
	case *ast.Ident:
		return typed.Name
	}
	return ""
}

// TestEveryPricePathStatesTheRegionalSurcharge fails when production code prices
// work without the regional surcharge: a pricing struct that leaves it out, or a
// new reader of the plain group ratio. A new path should use billedGroupFor, or set
// ResidencyMultiplier; extend the lists above only for a reason of the same kind.
func TestEveryPricePathStatesTheRegionalSurcharge(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	used := map[string]bool{}
	completed := map[ast.Expr]bool{}
	literals, readers := 0, 0
	for _, dir := range []string{"relay", "controller"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files := token.NewFileSet()
			file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, declaration := range file.Decls {
				where := filepath.ToSlash(relative) + ":"
				if function, ok := declaration.(*ast.FuncDecl); ok {
					where += function.Name.Name
				}
				ast.Inspect(declaration, func(node ast.Node) bool {
					switch typed := node.(type) {
					case *ast.CallExpr:
						// realtimeSettlementPricing completes the literal it receives.
						if typeName(typed.Fun) == "realtimeSettlementPricing" {
							for _, argument := range typed.Args {
								completed[argument] = true
							}
						}
					case *ast.CompositeLit:
						field, priced := surchargedLiterals[typeName(typed.Type)]
						if !priced || len(typed.Elts) == 0 {
							return true
						}
						literals++
						if !setsField(typed, field) && !completed[typed] {
							used[where] = true
							require.NotEmpty(t, surchargedElsewhere[where], "%s: %s does not set %s", files.Position(typed.Pos()), typeName(typed.Type), field)
						}
					case *ast.BasicLit:
						require.NotEqual(t, strconv.Quote(ctxkey.ChannelRatio), typed.Value, "%s: use billedGroupFor(c, meta).Ratio", files.Position(typed.Pos()))
					case *ast.SelectorExpr:
						if owner, ok := typed.X.(*ast.Ident); ok && owner.Name == "ctxkey" && typed.Sel.Name == "ChannelRatio" {
							readers++
							used[where] = true
							require.NotEmpty(t, rawGroupReaders[where], "%s: multiply prices by billedGroupFor(c, meta).Ratio instead of the plain group ratio", files.Position(typed.Pos()))
						}
					}
					return true
				})
			}
			return nil
		}))
	}
	require.Greater(t, literals, 15, "the scan must see the pricing code")
	require.Greater(t, readers, 10, "the scan must see the group ratio readers")
	for _, list := range []map[string]string{surchargedElsewhere, rawGroupReaders} {
		for where := range list {
			require.True(t, used[where], "%s no longer needs an exception", where)
		}
	}
}
