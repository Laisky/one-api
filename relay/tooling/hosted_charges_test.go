package tooling

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/groq"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestToolLogRows proves that the usage log, which gets one row for each counted call,
// stays small for tools charged by time and for absurd counters, while the charge
// covers every unit.
func TestToolLogRows(t *testing.T) {
	t.Parallel()
	source := HostedToolPolicy{ChannelType: channeltype.Groq, Provider: &groq.Adaptor{}}
	var receipt HostedToolReceipt
	receipt.addCall(groqCodeSecond, 90)
	receipt.addCall("browser_search", 5000)
	summary := &model.ToolUsageSummary{Counts: map[string]int{}, CostByTool: map[string]int64{}}
	cost := chargeHostedReceipt(t.Context(), source, "provider-model", receipt, summary)
	require.EqualValues(t, 90*25+5000*2500, cost)
	require.Equal(t, map[string]int{groqCodeSecond: 1, "browser_search": 1000}, summary.Counts)
	require.Equal(t, map[string]int64{groqCodeSecond: 90 * 25, "browser_search": 5000 * 2500}, summary.CostByTool)
}

// TestChatReceiptOfStreamedToolList proves how often the tool list of a streamed answer
// counts: an entry repeated under its index is one use, whatever detail each event
// adds, and an entry without an index is a use of its own.
func TestChatReceiptOfStreamedToolList(t *testing.T) {
	t.Parallel()
	delta := func(choice, entry string) string {
		return `{"choices":[{"index":` + choice + `,"delta":{"executed_tools":[` + entry + `]}}]}`
	}
	for name, tc := range map[string]struct {
		events []string
		want   map[string]int64
	}{
		"repeated with its result": {[]string{delta("0", `{"index":0,"name":"browser.search","type":"function"}`), delta("0", `{"index":0,"browser_results":[{}]}`)},
			map[string]int64{"browser_search": 1}},
		"kind only in its type": {[]string{delta("0", `{"index":0,"type":"browser.open"}`), delta("0", `{"index":0,"browser_results":[{}]}`)},
			map[string]int64{groqOpenPage: 1}},
		"two uses": {[]string{delta("0", `{"index":0,"name":"browser.search"}`), delta("0", `{"index":1,"name":"browser.open"}`)},
			map[string]int64{"browser_search": 1, groqOpenPage: 1}},
		"two answers": {[]string{delta("0", `{"index":0,"name":"browser.search"}`), delta("1", `{"index":0,"name":"browser.search"}`)},
			map[string]int64{"browser_search": 2}},
		"no index": {[]string{delta("0", `{"name":"browser.search"}`), delta("0", `{"name":"browser.search"},{"name":"browser.search"}`)},
			map[string]int64{"browser_search": 3}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			collector := &chatToolCollector{plan: &chatToolPlan{uses: []chatToolUse{{tool: "browser_search", price: "browser_search", limit: 10, report: chatToolInMessage}}}}
			for _, event := range append(tc.events, "[DONE]") {
				collector.ObserveEvent([]byte(event))
			}
			receipt, known := collector.Receipt()
			require.True(t, known)
			require.Equal(t, tc.want, receipt.Calls)
		})
	}
}
