package controller

// toolCallLimitReached is the tool result of a call the gateway did not run because
// the caller's limit was used up.
const toolCallLimitReached = "Tool call limit reached; this call was not executed. Answer with the results you already have."

// toolCallLimits counts the tool calls the gateway runs itself against the caller's
// limits: max_tool_calls for the whole request and max_uses for one tool. Its zero
// value allows any number of calls. One request uses it at a time.
type toolCallLimits struct {
	total   *int64
	perTool map[string]int64
	used    map[string]int64
	calls   int64
}

// limitTotal sets the limit for all tools together. Parameters: limit is the caller's
// max_tool_calls or the gateway's part of it; nil and a higher limit keep the current one.
func (l *toolCallLimits) limitTotal(limit *int64) {
	if limit != nil && (l.total == nil || *limit < *l.total) {
		l.total = limit
	}
}

// limitTool sets the limit of one tool. Parameters: name is the registry's key of
// the tool and uses its max_uses; nil or a non-positive value sets none.
func (l *toolCallLimits) limitTool(name string, uses *int64) {
	if uses == nil || *uses <= 0 {
		return
	}
	if l.perTool == nil {
		l.perTool = make(map[string]int64)
	}
	l.perTool[name] = *uses
}

// take counts one call. Parameters: name is the registry's key of the tool.
// Returns: false, counting nothing, when a limit is used up.
func (l *toolCallLimits) take(name string) bool {
	if l.total != nil && l.calls >= *l.total {
		return false
	}
	if limit, ok := l.perTool[name]; ok && l.used[name] >= limit {
		return false
	}
	if l.used == nil {
		l.used = make(map[string]int64)
	}
	l.used[name]++
	l.calls++
	return true
}

// release gives back a call that take counted and that did not run. Parameters:
// name is the registry's key of the tool.
func (l *toolCallLimits) release(name string) {
	l.used[name]--
	l.calls--
}
