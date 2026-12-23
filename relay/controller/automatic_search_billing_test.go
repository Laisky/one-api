package controller

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// automaticSearchFee is the quota of one Baichuan search: CNY 0.03, whatever starts it.
const automaticSearchFee = int64(2143)

// automaticSearchOptions describes a request without any tool. Parameters: name is the
// provider model, path the API of the caller, stream asks for a stream, and usage extends
// the usage object of the answer, starting with a comma. Returns: the options.
func automaticSearchOptions(name, path string, stream bool, usage string) hostedHTTPOptions {
	options := chatToolOptions(channeltype.Baichuan, "", stream)
	options.Path, options.Model = path, name
	switch path {
	case "/v1/responses":
		options.Body = fmt.Sprintf(`{"model":%q,"input":"hello","max_output_tokens":64,"stream":%t}`, name, stream)
	default: // Chat and the Claude Messages API share this shape
		options.Body = fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"max_tokens":64,"stream":%t}`, name, stream)
	}
	options.Response, options.Events = chatToolAnswer("", usage)
	return options
}

// TestAutomaticSearchCharges proves that the searches that a model runs without being
// asked are charged as often as the answer reports them, in every API format, and as an
// estimate when a finished answer does not report them. The fee does not depend on the
// group. Models that do not search on their own never cost one.
func TestAutomaticSearchCharges(t *testing.T) {
	const blind = "web_search: tool_uses_not_reported"
	for name, tc := range map[string]struct {
		model, usage string
		searches     int64
		estimate     string
	}{
		"once":             {model: "Baichuan-M3-Plus", usage: `,"search_count":1`, searches: 1},
		"several":          {model: "Baichuan-M2-Plus", usage: `,"search_count":3`, searches: 3},
		"none":             {model: "Baichuan-M3-Plus", usage: `,"search_count":0`},
		"not_reported":     {model: "Baichuan-M3-Plus", searches: 10, estimate: blind},
		"other_model":      {model: "Baichuan-M3"},
		"other_model_zero": {model: "Baichuan4-Turbo", usage: `,"search_count":0`},
	} {
		for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s%s/stream=%t", name, path, stream), func(t *testing.T) {
					options := automaticSearchOptions(tc.model, path, stream, tc.usage)
					options.Group = 2
					run := runHostedHTTP(t, options)
					require.Nil(t, run.Err, fmt.Sprint(run.Err))
					require.EqualValues(t, 1, run.Calls)
					require.Equal(t, 2*chatToolTokens+tc.searches*automaticSearchFee, run.Charge)
					var estimates []string
					if tc.estimate != "" {
						estimates = []string{tc.estimate}
					}
					require.Equal(t, estimates, chatToolEstimates(t, run))
				})
			}
		}
	}
}

// TestAutomaticSearchLimits proves that the searches are reserved before the request is
// sent, that a broken answer costs the reserved ones, and that an operator's own price and
// list of tools neither lose the fee nor refuse a model that cannot turn its search off.
func TestAutomaticSearchLimits(t *testing.T) {
	options := automaticSearchOptions("Baichuan-M3-Plus", "/v1/chat/completions", false, `,"search_count":1`)
	options.Balance = 10 * automaticSearchFee
	run := runHostedHTTP(t, options)
	require.NotNil(t, run.Err)
	require.Equal(t, http.StatusForbidden, run.Err.StatusCode)
	require.Zero(t, run.Calls)
	require.Zero(t, run.Charge)
	options.Balance += 5000
	run = runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.Equal(t, chatToolTokens+automaticSearchFee, run.Charge)

	options.Tooling = &model.ChannelToolingConfig{Whitelist: []string{"code_interpreter"}}
	run = runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.Equal(t, chatToolTokens+automaticSearchFee, run.Charge)
	options.Tooling = chatToolPrices(map[string]int64{"web_search": 700})
	run = runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.Equal(t, chatToolTokens+700, run.Charge)

	broken := automaticSearchOptions("Baichuan-M3-Plus", "/v1/chat/completions", true, "")
	broken.Events = broken.Events[:2]
	run = runHostedHTTP(t, broken)
	require.GreaterOrEqual(t, run.Charge, 10*automaticSearchFee)
	require.Equal(t, []string{"web_search: tool_uses_not_reported"}, chatToolEstimates(t, run))
}

// TestRequestedSearchOnBaichuan proves that the search a caller turns on for a model that
// does not search on its own is served, charged as often as reported and, when it stays
// off as documented, free.
func TestRequestedSearchOnBaichuan(t *testing.T) {
	for name, tc := range map[string]struct {
		settings, usage string
		searches        int64
	}{
		"on":           {settings: `{"enable":true,"search_mode":"quality_first"}`, usage: `,"search_count":2`, searches: 2},
		"on_unused":    {settings: `{"enable":true}`, usage: `,"search_count":0`},
		"on_no_report": {settings: `{"enable":true}`, searches: 10},
		"off":          {settings: `{"enable":false}`, usage: `,"search_count":0`},
	} {
		t.Run(name, func(t *testing.T) {
			options := chatToolOptions(channeltype.Baichuan, `,"tools":[{"type":"web_search","web_search":`+tc.settings+`}]`, false)
			options.Response, _ = chatToolAnswer("", tc.usage)
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.JSONEq(t, `[{"type":"web_search","web_search":`+tc.settings+`}]`, sentTools(t, run.Sent))
			require.Equal(t, chatToolTokens+tc.searches*automaticSearchFee, run.Charge)
		})
	}
}
