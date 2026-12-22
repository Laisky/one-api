package tooling

import "strings"

const (
	// BuiltinXSearch is xAI's search of X, charged for each post it returns.
	BuiltinXSearch = "x_search"
	// xSearchProfile is the price name of a profile that BuiltinXSearch returns. It
	// costs twice as much as a post.
	xSearchProfile = "x_search_profile"
	// attachmentSearch is the price name of a search in a file attached to a request.
	attachmentSearch = "attachment_search"
	// xSearchDefaultPosts is charged for a call of BuiltinXSearch whose results the
	// provider does not count.
	xSearchDefaultPosts = 10
)

// serverToolCounters is xAI's own count of the billable work of its tools. It decides
// the charge, because the output lists the calls but not their results, and does not
// list searches in attached files at all.
// Source: https://docs.grok.com/developers/pricing
type serverToolCounters struct {
	WebSearches  int64  `json:"web_search_calls"`
	XSearches    int64  `json:"x_search_calls"`
	Posts        *int64 `json:"x_posts_fetched"`
	Profiles     int64  `json:"x_users_fetched"`
	CodeRuns     int64  `json:"code_interpreter_calls"`
	FileSearches int64  `json:"file_search_calls"`
	Attachments  int64  `json:"document_search_calls"`
}

// receipt converts the counters. It takes no parameters. Returns: the work, without
// images, which the counters do not price.
func (n serverToolCounters) receipt() HostedToolReceipt {
	receipt := HostedToolReceipt{SearchesReported: true}
	receipt.addCall(BuiltinWebSearch, n.WebSearches)
	receipt.addCall(BuiltinFileSearch, n.FileSearches)
	receipt.addCall(attachmentSearch, n.Attachments)
	if n.CodeRuns > 0 {
		// A channel with OpenAI's prices charges the session instead of the call.
		receipt.addCall(BuiltinCodeInterpreter, n.CodeRuns)
		receipt.addSession(BuiltinCodeInterpreter, n.CodeRuns, EstimateContainerSession)
	}
	receipt.addCall(xSearchProfile, n.Profiles)
	if n.Posts != nil {
		receipt.addCall(BuiltinXSearch, *n.Posts)
	} else {
		receipt.addUncountedPosts(n.XSearches)
	}
	return receipt
}

// addUncountedPosts charges searches of X whose results are unknown. Parameters: calls
// is the number of searches.
func (r *HostedToolReceipt) addUncountedPosts(calls int64) {
	if calls > 0 {
		r.addCall(BuiltinXSearch, SaturatingToolAllowance(xSearchDefaultPosts, calls))
		r.estimate(BuiltinXSearch, EstimateUsesNotReported)
	}
}

// searchesX reports whether the item can be a call of BuiltinXSearch, which xAI lists
// as the call of a custom tool such as x_keyword_search. The caller may have a tool
// with such a name, so the declarations decide.
func (i hostedItem) searchesX() bool {
	return i.Type == "custom_tool_call" && strings.HasPrefix(i.Name, "x_")
}
