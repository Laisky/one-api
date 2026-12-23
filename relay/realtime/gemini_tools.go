package realtime

import (
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"strings"
)

// geminiToolsWithoutReceipt labels tool uses assumed for a turn that ended without its
// usage receipt.
const geminiToolsWithoutReceipt = "gemini_live_tools_without_receipt"

// maxGeminiTurnQueries bounds the queries remembered to recognize a repetition. Further
// queries of the same turn are all counted.
const maxGeminiTurnQueries = 1024

// geminiQueries counts the distinct work of one tool in one turn. Google repeats and
// extends its grounding metadata while a turn streams, and bills each unique query once.
type geminiQueries struct {
	used  bool
	seen  map[[sha256.Size]byte]struct{}
	extra int64
}

// add records one unit of work. Parameters: key identifies it within the turn; an empty
// one only proves that the tool ran. Returns: none.
func (q *geminiQueries) add(key string) {
	q.used = true
	if key == "" {
		return
	}
	digest := sha256.Sum256([]byte(key))
	if _, repeated := q.seen[digest]; repeated {
		return
	}
	if len(q.seen) >= maxGeminiTurnQueries {
		q.extra++
		return
	}
	if q.seen == nil {
		q.seen = make(map[[sha256.Size]byte]struct{})
	}
	q.seen[digest] = struct{}{}
}

// merge adds the work of next that earlier does not contain. Parameters: next is newly
// reported work and earlier the finished turn it may repeat. Returns: none.
func (q *geminiQueries) merge(next, earlier *geminiQueries) {
	if next.used && !earlier.used {
		q.used = true
	}
	for digest := range next.seen {
		if _, repeated := earlier.seen[digest]; repeated {
			continue
		}
		if q.seen == nil {
			q.seen = make(map[[sha256.Size]byte]struct{})
		}
		q.used, q.seen[digest] = true, struct{}{}
	}
	q.extra += next.extra
}

// count returns the reported units. Parameters: none.
func (q *geminiQueries) count() int64 { return int64(len(q.seen)) + q.extra }

// geminiToolTurn is the evidence of provider-run tools in one turn, by canonical tool name.
// hinted means that the receipt counts tool tokens; worked that the turn produced anything.
type geminiToolTurn struct {
	tools          map[string]*geminiQueries
	hinted, worked bool
}

// tool returns the evidence of one tool, which add can extend. Parameters: name is its
// canonical name.
func (t *geminiToolTurn) tool(name string) *geminiQueries {
	queries := t.tools[name]
	if queries == nil {
		if t.tools == nil {
			t.tools = make(map[string]*geminiQueries)
		}
		queries = &geminiQueries{}
		t.tools[name] = queries
	}
	return queries
}

// merge adds the evidence of next that earlier does not contain. Parameters: as
// geminiQueries.merge. Returns: none.
func (t *geminiToolTurn) merge(next, earlier *geminiToolTurn) {
	for name, queries := range next.tools {
		known := earlier.tools[name]
		if known == nil {
			known = &geminiQueries{}
		}
		t.tool(name).merge(queries, known)
	}
	t.hinted = t.hinted || next.hinted
	t.worked = t.worked || next.worked
}

// geminiToolMeter counts the provider-run tools of a Live session turn by turn. It
// belongs to the ledger's single writer.
type geminiToolMeter struct {
	plan *GeminiToolPlan
	// open is the running turn, last the turn whose receipt was committed.
	open, last geminiToolTurn
	// lost are the uses of turns that ended without a receipt.
	lost HostedUses
	seq  int64
}

// geminiToolContent is the part of a server frame's content that shows provider-run tools.
type geminiToolContent struct {
	Output    json.RawMessage `json:"outputTranscription"`
	Grounding struct {
		Web       []string        `json:"webSearchQueries"`
		Image     []string        `json:"imageSearchQueries"`
		Retrieval []string        `json:"retrievalQueries"`
		Entry     json.RawMessage `json:"searchEntryPoint"`
		Widget    string          `json:"googleMapsWidgetContextToken"`
		Chunks    []struct {
			Web       json.RawMessage `json:"web"`
			Image     json.RawMessage `json:"image"`
			Maps      json.RawMessage `json:"maps"`
			Retrieved json.RawMessage `json:"retrievedContext"`
		} `json:"groundingChunks"`
	} `json:"groundingMetadata"`
	URLs struct {
		Metadata []struct {
			URL string `json:"retrievedUrl"`
		} `json:"urlMetadata"`
	} `json:"urlContextMetadata"`
	Model *struct {
		Parts []struct {
			Code *struct {
				ID   string `json:"id"`
				Code string `json:"code"`
			} `json:"executableCode"`
			Call struct {
				ID   string `json:"id"`
				Type string `json:"toolType"`
				Args struct {
					Queries []string `json:"queries"`
					URLs    []string `json:"urls"`
				} `json:"args"`
			} `json:"toolCall"`
		} `json:"parts"`
	} `json:"modelTurn"`
}

// observe records the tool evidence of one validated server frame. Parameters: message
// is the frame and late reports that no turn runs since the last receipt, so the frame
// may repeat the metadata of the turn that receipt paid. Returns: none.
func (m *geminiToolMeter) observe(message []byte, late bool) {
	declared := m.plan.Declared()
	if declared.IsZero() {
		return
	}
	var event struct {
		Usage struct {
			ToolPrompt int64 `json:"toolUsePromptTokenCount"`
		} `json:"usageMetadata"`
		Content geminiToolContent `json:"serverContent"`
		Tool    json.RawMessage   `json:"toolCall"`
	}
	if json.Unmarshal(message, &event) != nil {
		return // The caller has already validated the envelope.
	}
	turn, earlier := geminiToolTurn{worked: event.Tool != nil, hinted: event.Usage.ToolPrompt > 0}, &geminiToolTurn{}
	m.content(&turn, event.Content, declared)
	if late {
		earlier = &m.last
	}
	m.open.merge(&turn, earlier)
}

// content reads the evidence of one frame into turn. Parameters: turn receives it, content is
// the decoded frame and declared the tools of the session. Returns: none.
func (m *geminiToolMeter) content(turn *geminiToolTurn, content geminiToolContent, declared HostedUses) {
	web := turn.tool(m.plan.webTool())
	turn.worked = turn.worked || content.Model != nil || content.Output != nil
	grounding := content.Grounding
	addQueries(web, "web:", grounding.Web)
	addQueries(web, "image:", grounding.Image)
	addQueries(turn.tool(HostedRetrieval), "", grounding.Retrieval)
	if present(grounding.Entry) {
		web.add("")
	}
	if grounding.Widget != "" {
		turn.tool(HostedMaps).add("")
	}
	for _, chunk := range grounding.Chunks {
		switch {
		case present(chunk.Maps):
			turn.tool(HostedMaps).add("")
		case present(chunk.Retrieved):
			turn.tool(HostedRetrieval).add("")
		case present(chunk.Web), present(chunk.Image):
			web.add("")
		}
	}
	for _, item := range content.URLs.Metadata {
		turn.tool(HostedURLContext).add("url:" + item.URL)
	}
	if content.Model == nil {
		return
	}
	for _, part := range content.Model.Parts {
		if part.Code != nil {
			// Gemini 2.x shows its own searches as executed code.
			if strings.Contains(part.Code.Code, "google_search") {
				web.add("")
			}
			if declared.Code > 0 {
				m.seq++
				turn.tool(HostedCodeExecution).add(partKey(part.Code.ID, m.seq))
			}
		}
		switch args := part.Call.Args; part.Call.Type {
		case "GOOGLE_SEARCH_WEB":
			web.add("")
			addQueries(web, "web:", args.Queries)
		case "GOOGLE_SEARCH_IMAGE":
			web.add("")
			addQueries(web, "image:", args.Queries)
		case "GOOGLE_MAPS":
			turn.tool(HostedMaps).add("")
			addQueries(turn.tool(HostedMaps), "maps:", args.Queries)
		case "FILE_SEARCH":
			turn.tool(HostedRetrieval).add("")
		case "URL_CONTEXT":
			addQueries(turn.tool(HostedURLContext), "url:", args.URLs)
		}
	}
}

// addQueries records nonempty queries. Parameters: q receives them, prefix separates
// kinds of queries that are billed separately and queries are the reported ones.
// Returns: none.
func addQueries(q *geminiQueries, prefix string, queries []string) {
	for _, query := range queries {
		if query = strings.TrimSpace(query); query != "" {
			q.add(prefix + query)
		}
	}
}

// partKey identifies one executed program. Parameters: id is the provider's identifier,
// often missing, and seq numbers the parts. Returns: the key.
func partKey(id string, seq int64) string {
	if id != "" {
		return "id:" + id
	}
	return "seq:" + strconv.FormatInt(seq, 10)
}

// present reports whether raw is a value other than null. Parameters: raw is a field.
func present(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// uses returns the charged uses of one turn. Parameters: turn is its evidence and
// missing reports that its receipt never came, so every tool with a price is assumed to
// have run once. Returns: the uses.
func (m *geminiToolMeter) uses(turn *geminiToolTurn, missing bool) HostedUses {
	var result HostedUses
	for name, queries := range turn.tools {
		result = result.Add(HostedUse(name, m.charged(name, queries)))
	}
	if missing || turn.hinted && result.IsZero() {
		result = result.Max(m.plan.Paid())
	}
	return result
}

// charged returns the uses that Google bills for the evidence of one tool in one turn.
// Parameters: name is the tool's canonical name and queries its evidence.
func (m *geminiToolMeter) charged(name string, queries *geminiQueries) int64 {
	switch {
	case name == HostedCodeExecution || name == HostedURLContext:
		return queries.count()
	case !queries.used:
		return 0
	case name == HostedRetrieval || m.plan.chargedPerPrompt():
		return 1 // Google charges retrieval by request.
	case name == HostedMaps:
		return max(queries.count()+GeminiUncitedQueries, GeminiMapsQueries)
	}
	return max(queries.count(), 1) + GeminiUncitedQueries
}

// take closes the turn that a receipt paid. Parameters: none. Returns: its uses.
func (m *geminiToolMeter) take() HostedUses {
	uses := m.uses(&m.open, false)
	m.last, m.open = m.open, geminiToolTurn{}
	return uses
}

// begin forgets the last paid turn, because another one produces output. Parameters:
// none. Returns: none.
func (m *geminiToolMeter) begin() { m.last = geminiToolTurn{} }

// miss closes a turn that ended without a receipt. Parameters: none. Returns: none.
func (m *geminiToolMeter) miss() {
	m.lost = m.lost.Add(m.uses(&m.open, true))
	m.open = geminiToolTurn{}
}

// DeclareTools connects the session's tool plan. It must be called before the first
// Observe. Parameters: plan is shared with the session's funding. Returns: none.
func (g *GeminiLedger) DeclareTools(plan *GeminiToolPlan) { g.tools.plan = plan }

// HostedUses returns the uses of provider-run tools that no committed receipt contains.
// Parameters: none. Returns: those of the running turn and those of turns that ended
// without a receipt.
func (g *GeminiLedger) HostedUses() (HostedUses, HostedUses) {
	return g.tools.uses(&g.tools.open, false), g.tools.lost
}

// MissTurn records a turn that may have run without being seen. Parameters: none.
// Returns: none. It must be called before Finish.
func (g *GeminiLedger) MissTurn() { g.tools.lost = g.tools.lost.Add(g.tools.plan.Paid()) }

// finishTools appends the uses that no receipt carries as a record without tokens.
// Parameters: unresolved reports that the last turn has no receipt. Returns: none.
func (g *GeminiLedger) finishTools(unresolved bool) {
	if unresolved && g.tools.open.worked || g.waiting {
		g.tools.miss()
	}
	var record Record
	if !g.tools.lost.IsZero() {
		record.Estimate = geminiToolsWithoutReceipt
	}
	g.tools.lost = g.tools.lost.Add(g.tools.take())
	if record.Tools = g.tools.lost.Counts(); record.Tools != nil {
		g.Ledger.Records = append(g.Ledger.Records, record)
	}
}
