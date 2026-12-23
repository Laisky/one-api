package realtime

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// toolLedger returns a collector whose session declared tools with a price of one quota.
// Parameters: perPrompt selects the charging unit and names are canonical tool names.
func toolLedger(perPrompt bool, names ...string) *GeminiLedger {
	plan := NewGeminiToolPlan(perPrompt)
	for _, name := range names {
		plan.Declare(name, 1)
	}
	ledger := NewGeminiLedger()
	ledger.DeclareTools(plan)
	return ledger
}

// observeFrames feeds frames to a collector. Parameters: t is the test, g the collector and
// frames the provider's messages. Returns: none.
func observeFrames(t *testing.T, g *GeminiLedger, frames ...string) {
	t.Helper()
	for _, frame := range frames {
		require.NoError(t, g.Observe([]byte(frame)))
	}
}

// Frames of a provider that searches.
const (
	toolWork    = `{"serverContent":{"modelTurn":{"parts":[{"text":"x"}]}}}`
	toolQueryA  = `{"serverContent":{"groundingMetadata":{"webSearchQueries":["a"]}}}`
	toolQueryAB = `{"serverContent":{"groundingMetadata":{"webSearchQueries":["a","b"]}}}`
	toolReceipt = `{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":10,"totalTokenCount":10}}`
	toolEnd     = `{"serverContent":{"turnComplete":true}}`
	toolUsage   = `{"usageMetadata":{"promptTokenCount":10,"totalTokenCount":10}}`
)

// TestGeminiToolMeterTurnScope covers which turn pays a query when metadata repeats,
// comes after its receipt, or belongs to a turn without one. One unreported query is
// added to every turn that searched.
func TestGeminiToolMeterTurnScope(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		frames []string
		// turns holds the search uses of every record, and estimated the label of the last.
		turns     []int64
		estimated bool
	}{
		"repeated_within_a_turn":      {frames: []string{toolWork, toolQueryA, toolQueryAB, toolQueryAB, toolReceipt}, turns: []int64{3}},
		"same_query_in_the_next_turn": {frames: []string{toolWork, toolQueryA, toolReceipt, toolWork, toolQueryA, toolReceipt}, turns: []int64{2, 2}},
		"next_turn_does_not_search":   {frames: []string{toolWork, toolQueryA, toolReceipt, toolWork, toolReceipt}, turns: []int64{2, 0}},
		"repeated_after_the_receipt":  {frames: []string{toolWork, toolQueryAB, toolReceipt, toolQueryAB}, turns: []int64{3}},
		// A new query after the receipt is charged, with its own unreported one, by the next record.
		"new_query_after_the_receipt":  {frames: []string{toolWork, toolQueryA, toolReceipt, toolQueryAB}, turns: []int64{2, 2}},
		"late_receipt":                 {frames: []string{toolWork, toolQueryAB, toolEnd, toolUsage}, turns: []int64{3}},
		"metadata_before_late_receipt": {frames: []string{toolWork, toolEnd, toolQueryAB, toolUsage}, turns: []int64{3}},
		"receipt_never_comes":          {frames: []string{toolWork, toolQueryAB, toolEnd}, turns: []int64{3}, estimated: true},
		"receipt_of_the_first_never_comes": {frames: []string{toolWork, toolQueryAB, toolEnd, toolWork, toolQueryA, toolReceipt},
			turns: []int64{2, 3}, estimated: true},
		"broken_off_without_a_search": {frames: []string{toolWork}, turns: []int64{1}, estimated: true},
		"idle":                        {frames: []string{`{"setupComplete":{}}`}},
	} {
		t.Run(name, func(t *testing.T) {
			g := toolLedger(false, HostedWebSearch)
			observeFrames(t, g, tc.frames...)
			ledger := g.Finish(false)
			var turns []int64
			for _, record := range ledger.Records {
				turns = append(turns, record.Tools[HostedWebSearch])
			}
			require.Equal(t, tc.turns, turns)
			if tc.estimated {
				last := ledger.Records[len(ledger.Records)-1]
				require.Equal(t, geminiToolsWithoutReceipt, last.Estimate)
				require.Zero(t, last.Tokens.Input+last.Tokens.Output)
			}
		})
	}
}

// TestGeminiToolMeterEvidence covers the metadata that proves a use, in the unit of both
// price lists, and evidence that must not cost anything.
func TestGeminiToolMeterEvidence(t *testing.T) {
	t.Parallel()
	content := func(body string) string { return `{"serverContent":{` + body + `}}` }
	for name, tc := range map[string]struct {
		perPrompt bool
		tools     []string
		frame     string
		want      HostedUses
	}{
		"queries":             {tools: []string{HostedWebSearch}, frame: content(`"groundingMetadata":{"webSearchQueries":["a","b"]}`), want: HostedUses{Search: 3}},
		"queries_per_prompt":  {perPrompt: true, tools: []string{HostedWebSearch}, frame: content(`"groundingMetadata":{"webSearchQueries":["a","b"]}`), want: HostedUses{Search: 1}},
		"image_queries":       {tools: []string{HostedWebSearch}, frame: content(`"groundingMetadata":{"webSearchQueries":["a"],"imageSearchQueries":["a"]}`), want: HostedUses{Search: 3}},
		"entry_point_only":    {tools: []string{HostedWebSearch}, frame: content(`"groundingMetadata":{"searchEntryPoint":{"renderedContent":"x"}}`), want: HostedUses{Search: 2}},
		"empty_metadata":      {tools: []string{HostedWebSearch}, frame: content(`"groundingMetadata":{}`)},
		"search_as_code":      {tools: []string{HostedWebSearch}, frame: content(`"modelTurn":{"parts":[{"executableCode":{"code":"google_search.search(queries=['a'])"}}]}`), want: HostedUses{Search: 2}},
		"tool_tokens_only":    {tools: []string{HostedWebSearch, HostedMaps}, frame: `{"usageMetadata":{"promptTokenCount":1,"toolUsePromptTokenCount":5,"totalTokenCount":6}}`, want: HostedUses{Search: 1, Maps: 1}},
		"dearer_search_named": {tools: []string{HostedWebSearch, HostedEnterpriseSearch}, frame: content(`"groundingMetadata":{"webSearchQueries":["a"]}`), want: HostedUses{Search: 2}},
		"maps_alone":          {tools: []string{HostedMaps}, frame: content(`"groundingMetadata":{"webSearchQueries":["a"]}`), want: HostedUses{Maps: 4}},
		"maps_per_prompt":     {perPrompt: true, tools: []string{HostedMaps}, frame: content(`"groundingMetadata":{"groundingChunks":[{"maps":{}}]}`), want: HostedUses{Maps: 1}},
		"maps_many_queries":   {tools: []string{HostedMaps}, frame: content(`"modelTurn":{"parts":[{"toolCall":{"toolType":"GOOGLE_MAPS","args":{"queries":["a","b","c","d"]}}}]}`), want: HostedUses{Maps: 5}},
		"own_data_by_request": {tools: []string{HostedRetrieval}, frame: content(`"groundingMetadata":{"retrievalQueries":["a","b"]}`), want: HostedUses{Retrieval: 1}},
		"url_context":         {tools: []string{HostedURLContext}, frame: content(`"urlContextMetadata":{"urlMetadata":[{"retrievedUrl":"u"},{"retrievedUrl":"u"},{"retrievedUrl":"v"}]}`), want: HostedUses{URL: 2}},
		"programs":            {tools: []string{HostedCodeExecution}, frame: content(`"modelTurn":{"parts":[{"executableCode":{"code":"1"}},{"executableCode":{"code":"1"}}]}`), want: HostedUses{Code: 2}},
		"no_tool_declared":    {frame: content(`"groundingMetadata":{"webSearchQueries":["a"]}`)},
	} {
		t.Run(name, func(t *testing.T) {
			g := toolLedger(tc.perPrompt, tc.tools...)
			observeFrames(t, g, toolWork, tc.frame)
			open, lost := g.HostedUses()
			require.Equal(t, tc.want, open)
			require.True(t, lost.IsZero())
		})
	}
}

// TestGeminiToolMeterUnseenTurn charges a turn that may have run without any frame, and
// keeps counting after the memory for queries is full.
func TestGeminiToolMeterUnseenTurn(t *testing.T) {
	t.Parallel()
	g := toolLedger(false, HostedWebSearch, HostedMaps, HostedCodeExecution)
	observeFrames(t, g, toolWork, toolReceipt)
	g.MissTurn()
	records := g.Finish(true).Records
	require.Len(t, records, 2)
	require.Nil(t, records[0].Tools)
	require.Equal(t, map[string]int64{HostedWebSearch: 1, HostedMaps: 1, HostedCodeExecution: 1}, records[1].Tools)

	many := toolLedger(false, HostedWebSearch)
	observeFrames(t, many, toolWork)
	for i := range maxGeminiTurnQueries + 10 {
		observeFrames(t, many, fmt.Sprintf(`{"serverContent":{"groundingMetadata":{"webSearchQueries":["q%d"]}}}`, i))
	}
	open, _ := many.HostedUses()
	require.EqualValues(t, maxGeminiTurnQueries+10+GeminiUncitedQueries, open.Search)
}

// TestGeminiToolPlanReserve funds more than one query where Google charges by query.
func TestGeminiToolPlanReserve(t *testing.T) {
	t.Parallel()
	byQuery, byPrompt := NewGeminiToolPlan(false), NewGeminiToolPlan(true)
	for _, plan := range []*GeminiToolPlan{byQuery, byPrompt} {
		plan.Declare(HostedWebSearch, 7)
		plan.Declare(HostedRetrieval, 2)
		plan.Declare(HostedCodeExecution, 0)
		require.Equal(t, HostedUses{Search: 1, Retrieval: 1}, plan.Paid(), "free tools need no money")
		require.Equal(t, HostedUses{Search: 1, Retrieval: 1, Code: 1}, plan.Declared())
	}
	require.Equal(t, HostedUses{Search: 5, Retrieval: 1}, byQuery.Reserve())
	require.Equal(t, HostedUses{Search: 1, Retrieval: 1}, byPrompt.Reserve())
	var none *GeminiToolPlan
	require.True(t, none.Reserve().IsZero())
	require.Equal(t, HostedUses{Search: 5}, HostedUsesOf(HostedUses{Search: 5}.Counts()))
}
