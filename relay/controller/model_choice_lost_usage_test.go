package controller

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
)

// TestModelChoiceWithoutUsage proves what a request that names several models costs when
// the answer breaks off before it states its usage or its model: the plausible output of
// the dearest model that may have answered. Its reservation can assume the largest output
// of a model whose price depends on the length of the request, which is not charged. The
// charge is that of the same request to the dearest model alone, on every route, with the
// client's output limit where the format requires one and without a limit elsewhere.
func TestModelChoiceWithoutUsage(t *testing.T) {
	const cheap, dear, reasoning = "gpt-4o-mini", "gpt-4o", "gpt-5"
	price := func(ratio float64, tiered bool) model.ModelConfigLocal {
		cfg := model.ModelConfigLocal{Ratio: ratio, CompletionRatio: 2, MaxTokens: 100_000}
		if tiered {
			cfg.Tiers = []model.ModelRatioTierLocal{{Ratio: 2 * ratio, CompletionRatio: 2, InputTokenThreshold: 200_000}}
		}
		return cfg
	}
	for _, route := range choiceRoutes {
		for name, tc := range map[string]struct {
			other  string
			tiered bool
			// shown reports that the text of the answer arrived. Only a model that reasons
			// can then have worked on something that the answer does not show.
			shown bool
		}{
			"flat": {dear, false, false}, "tiered": {dear, true, false}, "reasoning": {reasoning, true, false},
			"shown": {dear, true, true}, "shown_reasoning": {reasoning, true, true},
		} {
			t.Run(route.name+"/"+name, func(t *testing.T) {
				relay := func(requested, fields string) hostedHTTPRun {
					options := servedOptions(route, requested, "", fields, true, true)
					if tc.shown {
						_, events := servedAnswer(route.wire, "", false)
						text := slices.IndexFunc(events, func(event string) bool { return strings.Contains(event, `"Done."`) })
						require.GreaterOrEqual(t, text, 0)
						options.Events = events[:text+1]
					}
					options.Balance = 100_000_000     // the hold covers the largest output
					if route.path != "/v1/messages" { // which requires a limit
						options.Body = regexp.MustCompile(`"max_[a-z_]+":\d+,?`).ReplaceAllString(options.Body, "")
						require.NotContains(t, options.Body, "max_")
					}
					options.Prepare = func(c *gin.Context) {
						prepareChoice(c, route)
						mapping := c.GetStringMapString(ctxkey.ModelMapping)
						mapping["alias-other"] = tc.other
						c.Set(ctxkey.ModelMapping, mapping)
						require.NoError(t, c.MustGet(ctxkey.ChannelModel).(*model.Channel).SetModelPriceConfigs(map[string]model.ModelConfigLocal{
							cheap: price(1, tc.tiered), tc.other: price(10, tc.tiered)}))
					}
					run := runHostedHTTP(t, options)
					require.NotNil(t, run.Log, fmt.Sprint(run.Err))
					require.Equal(t, true, run.Log.Metadata["billing_estimated"])
					return run
				}
				alone, chosen, plain := relay(tc.other, ""), relay(cheap, `,"models":["alias-other"]`), relay(cheap, "")
				t.Logf("alone %d, chosen %d, plain %d", alone.Charge, chosen.Charge, plain.Charge)
				require.Less(t, plain.Charge, alone.Charge/5)
				require.GreaterOrEqual(t, chosen.Charge, alone.Charge)
				require.LessOrEqual(t, chosen.Charge, alone.Charge+alone.Charge/10)
				require.Less(t, chosen.Charge, int64(10*2*(4*config.DefaultMaxToken)), "not the largest output of the model")
			})
		}
	}
}
