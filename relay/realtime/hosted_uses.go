package realtime

import (
	"sync"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/one-api/common/helper"
)

// Refusals of a tool that Google would run during a Live session.
var (
	// ErrHostedToolForbidden reports a tool that the channel's policy leaves out.
	ErrHostedToolForbidden = errors.New("tool is not allowed on this channel")
	// ErrHostedToolUnpriced reports an allowed tool whose use nobody could charge.
	ErrHostedToolUnpriced = errors.New("tool has no price on this channel")
)

// Canonical names of the tools that Google runs itself during a Live session. They are
// the keys of Record.Tools, of the tool log and of a channel's tool prices and
// whitelist. The first four carry a price per use; code execution and URL context cost
// only the tokens of the receipt unless an operator prices them.
const (
	HostedWebSearch        = "web_search"
	HostedEnterpriseSearch = "web_grounding_enterprise"
	HostedMaps             = "google_maps_grounding"
	HostedRetrieval        = "grounding_with_your_data"
	HostedCodeExecution    = "code_execution"
	HostedURLContext       = "url_context"
)

// HostedUses counts charged uses of provider-run tools. It is comparable, so an
// Estimate that contains one stays comparable too.
type HostedUses struct {
	Search, Enterprise, Maps, Retrieval, Code, URL int64
}

// counter returns the counter of one tool, or nil for an unknown name. Parameters: name is a
// canonical name.
func (u *HostedUses) counter(name string) *int64 {
	switch name {
	case HostedWebSearch:
		return &u.Search
	case HostedEnterpriseSearch:
		return &u.Enterprise
	case HostedMaps:
		return &u.Maps
	case HostedRetrieval:
		return &u.Retrieval
	case HostedCodeExecution:
		return &u.Code
	case HostedURLContext:
		return &u.URL
	}
	return nil
}

// HostedUse returns n uses of one tool. Parameters: name is a canonical name and n the
// number of uses. Returns: the count, zero for an unknown name.
func HostedUse(name string, n int64) (uses HostedUses) {
	if counter := uses.counter(name); counter != nil {
		*counter = n
	}
	return uses
}

// combine applies one operation to every tool. Parameters: other is the second operand
// and op the operation. Returns: the result.
func (u HostedUses) combine(other HostedUses, op func(a, b int64) int64) HostedUses {
	return HostedUses{Search: op(u.Search, other.Search), Enterprise: op(u.Enterprise, other.Enterprise),
		Maps: op(u.Maps, other.Maps), Retrieval: op(u.Retrieval, other.Retrieval),
		Code: op(u.Code, other.Code), URL: op(u.URL, other.URL)}
}

// Add returns the saturating sum of u and other. Parameters: other is a second
// nonnegative count. Returns: the sum.
func (u HostedUses) Add(other HostedUses) HostedUses { return u.combine(other, helper.SaturatingAdd) }

// Max returns the larger count of every tool. Parameters: other is a second count.
// Returns: the maximum of each tool.
func (u HostedUses) Max(other HostedUses) HostedUses {
	return u.combine(other, func(a, b int64) int64 { return max(a, b) })
}

// IsZero reports whether no tool was used. Parameters: none.
func (u HostedUses) IsZero() bool { return u == HostedUses{} }

// HostedUsesOf is the inverse of Counts. Parameters: counts holds uses by canonical name.
// Returns: the uses, without unknown names.
func HostedUsesOf(counts map[string]int64) HostedUses {
	var uses HostedUses
	for name, n := range counts {
		uses = uses.Add(HostedUse(name, max(n, 0)))
	}
	return uses
}

// Counts returns the used tools by canonical name. Parameters: none. Returns: nil when
// no tool was used.
func (u HostedUses) Counts() map[string]int64 {
	if u.IsZero() {
		return nil
	}
	counts := make(map[string]int64)
	for _, name := range []string{HostedWebSearch, HostedEnterpriseSearch, HostedMaps, HostedRetrieval, HostedCodeExecution, HostedURLContext} {
		if n := *u.counter(name); n > 0 {
			counts[name] = n
		}
	}
	return counts
}

// HostedToolGate decides which provider-run tools a session may declare. A SpendGate
// that implements it also prices HostedUses; without it no such tool is admitted.
type HostedToolGate interface {
	// AdmitHostedTool checks the channel's tool policy. Parameters: name is a
	// canonical name. Returns: the quota of one use, or an error wrapping
	// ErrHostedToolForbidden or ErrHostedToolUnpriced.
	AdmitHostedTool(name string) (int64, error)
}

// Upper bounds of the search work that Google bills but does not report. It documents
// that groundingMetadata.webSearchQueries "is not a billing count": it leaves out the
// uncited queries of a reasoning model, which are billed. Maps requests report no
// queries at all, and the documented examples of one request run up to four.
// Sources, read 2026-12-22:
// https://ai.google.dev/gemini-api/docs/google-search#counting-billed-search-queries and
// https://docs.cloud.google.com/gemini/platform/models/grounding/grounding-with-google-maps#billing
const (
	// GeminiUncitedQueries is added to the reported queries of a turn that searched.
	GeminiUncitedQueries = 1
	// GeminiMapsQueries is the least number of queries charged for a turn that used Maps.
	GeminiMapsQueries = 4
	// geminiReservedQueries is what a turn that has not searched yet must be able to pay.
	geminiReservedQueries = 5
)

// GeminiToolPlan holds the provider-run tools that a Live session declared. Both
// directions of the session use it: the caller can declare tools again while it runs.
type GeminiToolPlan struct {
	mu        sync.Mutex
	perPrompt bool
	declared  HostedUses
	paid      HostedUses
	web       string
	webPrice  int64
}

// NewGeminiToolPlan returns a plan without tools. Parameters: perPrompt means that
// Google charges one use for each grounded turn, as for Gemini 2.x, instead of one for
// each search query. Returns: the plan.
func NewGeminiToolPlan(perPrompt bool) *GeminiToolPlan { return &GeminiToolPlan{perPrompt: perPrompt} }

// Declare adds one admitted tool. A tool stays declared when the caller replaces its
// tools, because a running turn may still use it. Parameters: name is the canonical name
// and quota the price of one use. Returns: none.
func (p *GeminiToolPlan) Declare(name string, quota int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	use := HostedUse(name, 1)
	p.declared = p.declared.Max(use)
	if quota > 0 {
		p.paid = p.paid.Max(use)
	}
	// Both searches report the same metadata, so the dearer one names their queries.
	if (name == HostedWebSearch || name == HostedEnterpriseSearch) && (p.web == "" || quota > p.webPrice) {
		p.web, p.webPrice = name, quota
	}
}

// Declared returns one use of every declared tool. Parameters: none.
func (p *GeminiToolPlan) Declared() HostedUses {
	if p == nil {
		return HostedUses{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.declared
}

// Paid returns one use of every declared tool that has a price per use, which is what a
// turn without a receipt is charged at least. Parameters: none.
func (p *GeminiToolPlan) Paid() HostedUses {
	if p == nil {
		return HostedUses{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paid
}

// Reserve returns the uses that must be funded before a turn starts. Parameters: none.
func (p *GeminiToolPlan) Reserve() HostedUses {
	paid := p.Paid()
	if p == nil || p.perPrompt {
		return paid
	}
	paid.Search, paid.Enterprise, paid.Maps = paid.Search*geminiReservedQueries, paid.Enterprise*geminiReservedQueries, paid.Maps*geminiReservedQueries
	return paid
}

// webTool names the tool that reported web search queries belong to. Parameters: none.
// Returns: Maps when it is the only declared tool that searches.
func (p *GeminiToolPlan) webTool() string {
	if p == nil {
		return HostedWebSearch
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.web != "":
		return p.web
	case p.declared.Maps > 0:
		return HostedMaps
	}
	return HostedWebSearch
}

// chargedPerPrompt reports the unit of a grounded turn. Parameters: none.
func (p *GeminiToolPlan) chargedPerPrompt() bool { return p != nil && p.perPrompt }
