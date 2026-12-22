package tooling

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

// EstimateSourcePrefix starts the source of a tool usage entry whose charge is an upper
// bound; the reason follows.
const EstimateSourcePrefix = "estimate:"

// Labels of Chat tool charges that are upper bounds.
const (
	// EstimateUsesNotReported marks a tool charged for the most calls its request can
	// have caused, because the provider does not report them.
	EstimateUsesNotReported = "tool_uses_not_reported"
	// EstimateRunTime marks code execution charged for the whole request time, because
	// the provider charges by time and does not report it.
	EstimateRunTime = "tool_run_time_not_reported"
	// EstimateToolKind marks a call of unknown kind charged as the most expensive one.
	EstimateToolKind = "tool_kind_unknown"
)

// chatToolCollector derives the hosted tool work of a Chat answer from the fields in
// which the providers report it.
type chatToolCollector struct {
	plan    *chatToolPlan
	started time.Time
	// counts holds the uses the usage object reports, by tool name.
	counts map[string]int64
	// message holds the uses the message lists, by choice and position.
	message map[[2]int]chatMessageTool
	// usage, cost and ended report whether the answer had a usage object, a reported
	// cost, and an end.
	usage, cost, ended bool
}

// chatMessageTool is a tool use listed in a message.
type chatMessageTool struct {
	Index     *int            `json:"index"`
	Name      string          `json:"name"`
	Type      string          `json:"type"`
	Browser   json.RawMessage `json:"browser_results"`
	Code      json.RawMessage `json:"code_results"`
	Function  *chatToolTarget `json:"function"`
	Arguments json.RawMessage `json:"arguments"`
}

// chatToolTarget is the function a tool call names.
type chatToolTarget struct {
	Name string `json:"name"`
}

// chatToolMessage is the part of a Chat message, or of a delta, that lists tool uses.
type chatToolMessage struct {
	Executed []chatMessageTool `json:"executed_tools"`
	Calls    []chatMessageTool `json:"tool_calls"`
}

// ObserveResponse reads a buffered Chat answer. Parameters: raw is the document.
func (c *chatToolCollector) ObserveResponse(raw []byte) {
	if c.observe(raw) {
		c.ended = true
	}
}

// ObserveEvent reads one event of a streamed Chat answer. Parameters: raw is its data.
func (c *chatToolCollector) ObserveEvent(raw []byte) {
	if string(raw) == "[DONE]" {
		c.ended = true
		return
	}
	c.observe(raw)
}

// observe reads one Chat document. Parameters: raw is a response or a chunk. Returns:
// whether it could be read.
func (c *chatToolCollector) observe(raw []byte) bool {
	var root struct {
		Choices []struct {
			Index   int             `json:"index"`
			Message chatToolMessage `json:"message"`
			Delta   chatToolMessage `json:"delta"`
			Finish  *string         `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		return false
	}
	for _, choice := range root.Choices {
		c.ended = c.ended || (choice.Finish != nil && *choice.Finish != "")
		for _, message := range []chatToolMessage{choice.Message, choice.Delta} {
			for _, tool := range message.Executed {
				c.list(choice.Index, tool)
			}
			for _, call := range message.Calls {
				if call.Function != nil && strings.HasPrefix(call.Function.Name, "$") {
					c.list(choice.Index, call) // a builtin_function the provider runs
				}
			}
		}
	}
	if len(root.Usage) > 0 && string(root.Usage) != "null" {
		c.readUsage(root.Usage)
	}
	return true
}

// list records a tool use of a message. A stream may repeat an entry with more detail
// under the same index; an entry without one counts as a further use. Parameters:
// choice is the index of its message's choice.
func (c *chatToolCollector) list(choice int, tool chatMessageTool) {
	position := -1 - len(c.message)
	if tool.Index != nil {
		position = *tool.Index
	}
	if c.message == nil {
		c.message = map[[2]int]chatMessageTool{}
	}
	key := [2]int{choice, position}
	known := c.message[key]
	if tool.Name == "" {
		tool.Name = known.Name
	}
	if tool.Function == nil || tool.Function.Name == "" {
		tool.Function = known.Function
	}
	if len(tool.Code) == 0 {
		tool.Code = known.Code
	}
	if len(tool.Browser) == 0 {
		tool.Browser = known.Browser
	}
	c.message[key] = tool
}

// readUsage reads the counters of a usage object. Counters are cumulative, so the
// largest one counts. Parameters: raw is the object.
func (c *chatToolCollector) readUsage(raw json.RawMessage) {
	type counter map[string]json.RawMessage
	type searches struct {
		Search struct {
			Count json.Number `json:"count"`
		} `json:"search"`
	}
	var usage struct {
		Cost        *float64 `json:"cost"`
		ToolUsage   counter  `json:"tool_usage"`                     // Volcengine Ark, Tencent TokenHub
		ServerSide  counter  `json:"server_side_tool_usage_details"` // xAI
		ServerTools counter  `json:"server_tool_use_details"`        // OpenRouter
		PromptUsage struct {
			WebSearch json.RawMessage `json:"web_search"`
		} `json:"prompt_tokens_details"` // Baidu Qianfan
		SearchCount json.RawMessage `json:"search_count"` // Baichuan
		XTools      searches        `json:"x_tools"`      // Alibaba, with include_tool_usage
		Plugins     searches        `json:"plugins"`      // Alibaba's native API
	}
	c.usage = true
	if err := json.Unmarshal(raw, &usage); err != nil {
		return // no counter has another type; without one the most uses are charged
	}
	c.cost = c.cost || usage.Cost != nil
	for _, group := range []counter{usage.ToolUsage, usage.ServerSide, usage.ServerTools} {
		for name, value := range group {
			for _, suffix := range []string{"_requests", "_calls", "_call"} {
				name = strings.TrimSuffix(name, suffix)
			}
			c.count(canonicalBuiltinInvocationName(name), value)
		}
	}
	c.count(BuiltinWebSearch, usage.PromptUsage.WebSearch)
	c.count(BuiltinWebSearch, usage.SearchCount)
	c.count(BuiltinWebSearch, json.RawMessage(usage.XTools.Search.Count))
	c.count(BuiltinWebSearch, json.RawMessage(usage.Plugins.Search.Count))
}

// count records a counter. Parameters: name is the tool and raw a JSON number; any
// other value is ignored.
func (c *chatToolCollector) count(name string, raw json.RawMessage) {
	var value *float64
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value == nil || *value < 0 {
		return
	}
	if c.counts == nil {
		c.counts = map[string]int64{}
	}
	c.counts[name] = max(c.counts[name], int64(math.Min(math.Ceil(*value), math.MaxInt32)))
}

// Receipt returns the work to charge and true: what the answer reports and, where it
// reports nothing or broke off before it could, the most the request can have caused,
// labelled as an estimate.
func (c *chatToolCollector) Receipt() (HostedToolReceipt, bool) {
	var receipt HostedToolReceipt
	c.addListed(&receipt)
	for _, use := range c.plan.uses {
		counted, reported := c.counts[use.tool]
		switch {
		case use.report == chatToolInCost && c.cost:
		case use.report != chatToolInMessage && (reported || (use.report == chatToolInUsage && c.usage && !c.needsCount(use))):
			receipt.addCall(use.price, counted)
		case use.report == chatToolInMessage && c.ended:
		default:
			most := use.limit
			if use.price == groqCodeSecond {
				most = c.seconds()
			}
			if more := most - receipt.Calls[use.price]; more > 0 {
				receipt.addCall(use.price, more)
				receipt.estimate(use.price, EstimateUsesNotReported)
			}
		}
	}
	return receipt, true
}

// needsCount reports whether a usage object without a counter leaves the uses open:
// Alibaba adds the counter only on request. Parameters: use is the tool.
func (c *chatToolCollector) needsCount(use chatToolUse) bool {
	return use.spelling == "enable_search"
}

// seconds returns the time since the request started, rounded up: the built-in tools of
// one answer run one after the other, so none of them ran longer together.
func (c *chatToolCollector) seconds() int64 {
	return max(int64(math.Ceil(time.Since(c.started).Seconds())), 1)
}

// addListed adds the uses listed in the messages. Parameters: receipt receives them.
func (c *chatToolCollector) addListed(receipt *HostedToolReceipt) {
	uses := map[string]chatToolUse{}
	for _, use := range c.plan.uses {
		uses[use.tool] = use
	}
	ranCode := false
	for _, tool := range c.message {
		if tool.Function != nil {
			if use, ok := uses[strings.ToLower(tool.Function.Name)]; ok {
				receipt.addCall(use.price, 1)
			}
			continue
		}
		label := strings.ToLower(tool.Name + " " + tool.Type)
		browser, hasBrowser := uses["browser_search"]
		code, hasCode := uses[BuiltinCodeInterpreter]
		isCode := strings.Contains(label, "python") || strings.Contains(label, "code") || (len(tool.Code) > 0 && string(tool.Code) != "null")
		switch {
		case hasCode && (isCode || !hasBrowser):
			if code.price != groqCodeSecond {
				receipt.addCall(code.price, 1)
			} else {
				ranCode = true
			}
		case !hasBrowser:
		case browser.operator:
			receipt.addCall(browser.price, 1)
		case strings.Contains(label, "open"):
			receipt.addCall(groqOpenPage, 1)
		default:
			receipt.addCall(browser.price, 1)
			if !strings.Contains(label, "search") {
				receipt.estimate(browser.price, EstimateToolKind)
			}
		}
	}
	if ranCode {
		receipt.addCall(groqCodeSecond, c.seconds())
		receipt.estimate(groqCodeSecond, EstimateRunTime)
	}
}
