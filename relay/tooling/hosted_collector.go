package tooling

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"sync"
)

const (
	// containerSessionSeconds is the length of one billed container session.
	containerSessionSeconds = 20 * 60
	// maxKnownContainers bounds the process-wide container size memory.
	maxKnownContainers = 4096
)

// containerSizeMemory remembers the memory of containers created through this
// process, because a later request that names one by ID does not state its size.
type containerSizeMemory struct {
	mu    sync.Mutex
	sizes map[string]int
}

// knownContainers is shared by every transport.
var knownContainers = &containerSizeMemory{sizes: make(map[string]int)}

// resolve returns the size to charge for a container and remembers it.
// Parameters: id is the provider's container ID and declared the size the request
// states, zero when it states none. Returns: the larger of the declared and the
// remembered size, zero when neither is known.
func (m *containerSizeMemory) resolve(id string, declared int) int {
	if id == "" {
		return declared
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	size := max(m.sizes[id], declared)
	if size > 0 {
		if len(m.sizes) >= maxKnownContainers {
			clear(m.sizes)
		}
		m.sizes[id] = size
	}
	return size
}

// hostedItem is the billing view of one hosted tool output item.
type hostedItem struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	ContainerID string `json:"container_id"`
	Size        string `json:"size"`
	Quality     string `json:"quality"`
	Action      *struct {
		Type string `json:"type"`
	} `json:"action"`
	Environment *struct {
		Type        string `json:"type"`
		ContainerID string `json:"container_id"`
	} `json:"environment"`
}

// hostedResponse is the billing view of a Responses object.
type hostedResponse struct {
	ID          string          `json:"id"`
	Object      string          `json:"object"`
	CreatedAt   float64         `json:"created_at"`
	CompletedAt float64         `json:"completed_at"`
	Tools       json.RawMessage `json:"tools"`
	Output      []hostedItem    `json:"output"`
	ToolUsage   *struct {
		WebSearch *struct {
			NumRequests *int64 `json:"num_requests"`
		} `json:"web_search"`
		ImageGen *hostedImageUsage `json:"image_gen"`
	} `json:"tool_usage"`
	Usage *struct {
		ServerTools *serverToolCounters `json:"server_side_tool_usage_details"`
	} `json:"usage"`
}

// hostedImageUsage is response.tool_usage.image_gen.
type hostedImageUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	Input        struct {
		Image int64 `json:"image_tokens"`
		Text  int64 `json:"text_tokens"`
	} `json:"input_tokens_details"`
	Cached struct {
		Image int64 `json:"cached_image_tokens"`
		Text  int64 `json:"cached_text_tokens"`
	} `json:"cached_tokens_details"`
}

// hostedDeclarations are the hosted tools a request declared. Known is false when
// the declaration is unavailable, for example behind a stored prompt.
type hostedDeclarations struct {
	known bool
	tools []hostedDeclaration
}

// parseHostedDeclarations reads a raw tools array. Parameters: tools may be
// empty. Returns: the declarations, unknown for a missing or unreadable array.
func parseHostedDeclarations(tools json.RawMessage) hostedDeclarations {
	if len(bytes.TrimSpace(tools)) == 0 {
		return hostedDeclarations{}
	}
	declared, err := declaredHostedTools(tools)
	return hostedDeclarations{known: err == nil, tools: declared}
}

// declares reports whether the canonical tool is among the declarations.
func (d hostedDeclarations) declares(tool string) bool {
	return slices.ContainsFunc(d.tools, func(declared hostedDeclaration) bool { return declared.Tool == tool })
}

// openResponse is a response whose terminal event has not arrived.
type openResponse struct {
	object hostedResponse
	items  []hostedItem
}

// HostedToolCollector derives the billable hosted tool work from the events or
// the JSON body of one or more Responses. It is safe for concurrent use. Repeated
// events, and the same item in an item event and in the finished response, count
// once.
type HostedToolCollector struct {
	mu       sync.Mutex
	declared hostedDeclarations
	open     []*openResponse
	closed   map[string]struct{}
	receipt  HostedToolReceipt
	observed bool
}

// NewHostedToolCollector returns a collector. Parameters: tools is the raw tools
// array of the request, used when a response does not repeat its tools.
func NewHostedToolCollector(tools json.RawMessage) *HostedToolCollector {
	collector := &HostedToolCollector{closed: make(map[string]struct{})}
	collector.Declare(tools)
	return collector
}

// Declare adds the tools of a request sent on the same connection. Parameters:
// tools is the raw array. Responses that do not repeat their tools are charged for
// the costliest declaration seen, because events do not name their request.
func (c *HostedToolCollector) Declare(tools json.RawMessage) {
	declared := parseHostedDeclarations(tools)
	if !declared.known {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.declared.known = true
	c.declared.tools = append(c.declared.tools, declared.tools...)
}

// ObserveEvent records one Responses stream event. Parameters: event is the JSON
// of an SSE data line or WebSocket frame; it is not retained. Events without
// billing evidence and invalid JSON are ignored.
func (c *HostedToolCollector) ObserveEvent(event []byte) {
	if isDeltaEvent(event) {
		return
	}
	var decoded struct {
		Type     string          `json:"type"`
		Item     *hostedItem     `json:"item"`
		Response *hostedResponse `json:"response"`
	}
	if err := json.Unmarshal(event, &decoded); err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case strings.HasPrefix(decoded.Type, "response.output_item.") && decoded.Item != nil:
		c.observed = true
		c.addItem(c.current(), *decoded.Item)
	case decoded.Response != nil:
		switch decoded.Type {
		case "response.completed", "response.done", "response.incomplete", "response.failed", "response.cancelled":
			c.finish(*decoded.Response)
		case "response.created", "response.queued", "response.in_progress":
			c.begin(*decoded.Response)
		}
	}
}

// ObserveResponse records a complete Responses object. Parameters: body is its
// JSON, bare or wrapped in a response member as in failed envelopes. Other bodies
// are ignored.
func (c *HostedToolCollector) ObserveResponse(body []byte) {
	var decoded struct {
		hostedResponse
		Response *hostedResponse `json:"response"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return
	}
	response := decoded.hostedResponse
	if decoded.Response != nil {
		response = *decoded.Response
	}
	if response.Object != "response" && len(response.Output) == 0 && response.ToolUsage == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finish(response)
}

// Receipt returns the work observed so far, including the items of responses
// that never finished, because the provider has already run them. It takes no
// parameters. Returns: the receipt, and whether any Responses event was seen.
func (c *HostedToolCollector) Receipt() (HostedToolReceipt, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var receipt HostedToolReceipt
	receipt.Merge(c.receipt)
	for _, response := range c.open {
		receipt.Merge(responseReceipt(response.object, response.items, c.declarationsOf(response.object)))
	}
	return receipt, c.observed
}

// isDeltaEvent recognizes content deltas by their leading type, so the bulk of a
// stream is not decoded. Parameters: event is the raw JSON. Returns: false for
// anything it does not recognize.
func isDeltaEvent(event []byte) bool {
	rest, ok := bytes.CutPrefix(bytes.TrimSpace(event), []byte(`{"type":"response.`))
	if !ok {
		return false
	}
	name, _, ok := bytes.Cut(rest[:min(len(rest), 128)], []byte(`"`))
	return ok && bytes.HasSuffix(name, []byte(".delta"))
}

// begin opens the response described by a lifecycle event. Parameters: object is
// the partial response. Returns: its state, nil when it has already finished.
func (c *HostedToolCollector) begin(object hostedResponse) *openResponse {
	c.observed = true
	if object.ID != "" {
		if _, done := c.closed[object.ID]; done {
			return nil
		}
		for _, response := range c.open {
			if response.object.ID == object.ID {
				if len(object.Tools) == 0 {
					object.Tools = response.object.Tools
				}
				response.object = object
				return response
			}
		}
	}
	// Item events that arrived first belong to the response that names itself now,
	// and a state without an ID continues the latest response.
	if last := c.last(); last != nil && (last.object.ID == "" || object.ID == "") {
		object.ID = firstNonEmpty(object.ID, last.object.ID)
		if len(object.Tools) == 0 {
			object.Tools = last.object.Tools
		}
		last.object = object
		return last
	}
	response := &openResponse{object: object}
	c.open = append(c.open, response)
	return response
}

// last returns the most recently opened response, nil when none is open.
func (c *HostedToolCollector) last() *openResponse {
	if len(c.open) == 0 {
		return nil
	}
	return c.open[len(c.open)-1]
}

// current returns the response item events belong to, opening an unnamed one when
// the stream has not announced any.
func (c *HostedToolCollector) current() *openResponse {
	if last := c.last(); last != nil {
		return last
	}
	response := &openResponse{}
	c.open = append(c.open, response)
	return response
}

// addItem records the latest state of one output item. Parameters: target is the
// response that receives a new item and item the reported state.
func (c *HostedToolCollector) addItem(target *openResponse, item hostedItem) {
	if !item.hosted() {
		return
	}
	if item.ID != "" {
		if _, done := c.closed[item.ID]; done {
			return
		}
		for _, response := range c.open {
			for i := range response.items {
				if response.items[i].ID != item.ID {
					continue
				}
				if response == target {
					response.items[i] = item
					return
				}
				response.items = slices.Delete(response.items, i, i+1)
				break
			}
		}
	}
	target.items = append(target.items, item)
}

// finish closes a response with its terminal object. Parameters: object is the
// provider's final state; its item list completes the item events.
func (c *HostedToolCollector) finish(object hostedResponse) {
	response := c.begin(object)
	if response == nil {
		return
	}
	// Items without an ID cannot be matched to their events: the longer of the
	// two lists counts.
	unnamed := func(item hostedItem) bool { return item.ID == "" }
	var final []hostedItem
	for _, item := range object.Output {
		if unnamed(item) && item.hosted() {
			final = append(final, item)
			continue
		}
		c.addItem(response, item)
	}
	earlier := 0
	for _, item := range response.items {
		if unnamed(item) {
			earlier++
		}
	}
	if len(final) >= earlier {
		response.items = append(slices.DeleteFunc(response.items, unnamed), final...)
	}

	c.receipt.Merge(responseReceipt(response.object, response.items, c.declarationsOf(response.object)))
	for _, item := range response.items {
		if item.ID != "" {
			c.closed[item.ID] = struct{}{}
		}
	}
	if response.object.ID != "" {
		c.closed[response.object.ID] = struct{}{}
	}
	c.open = slices.DeleteFunc(c.open, func(other *openResponse) bool { return other == response })
}

// declarationsOf returns the tools a response ran with: the ones it repeats,
// otherwise the ones its connection declared. Parameters: object is the response.
func (c *HostedToolCollector) declarationsOf(object hostedResponse) hostedDeclarations {
	if echoed := parseHostedDeclarations(object.Tools); echoed.known {
		return echoed
	}
	return c.declared
}

// hosted reports whether the item type stands for provider-hosted tool work.
func (i hostedItem) hosted() bool {
	switch i.Type {
	case "web_search_call", "file_search_call", "code_interpreter_call", "shell_call", "image_generation_call":
		return true
	default:
		return i.searchesX()
	}
}

// responseReceipt derives the billable work of one response. Parameters:
// response is its latest object, items are its hosted output items without
// repetitions, and declared its hosted tools. Returns: the receipt.
func responseReceipt(response hostedResponse, items []hostedItem, declared hostedDeclarations) HostedToolReceipt {
	var receipt HostedToolReceipt
	var searches, postSearches int64
	var images []hostedItem
	containers := make(map[string]hostedContainer)
	for _, item := range items {
		switch item.Type {
		case "web_search_call":
			// Only searches are charged; opening or searching within a page is not.
			if item.Action == nil || item.Action.Type == "" || strings.EqualFold(item.Action.Type, "search") {
				searches++
			}
		case "file_search_call":
			receipt.addCall(BuiltinFileSearch, 1)
		case "code_interpreter_call":
			receipt.addCall(BuiltinCodeInterpreter, 1)
			addContainer(containers, BuiltinCodeInterpreter, item.ContainerID, declared)
		case "shell_call":
			if shellRunsAtCaller(item, declared) {
				continue
			}
			receipt.addCall(BuiltinShell, 1)
			id := ""
			if item.Environment != nil {
				id = item.Environment.ContainerID
			}
			addContainer(containers, BuiltinShell, id, declared)
		case "image_generation_call":
			images = append(images, item)
		default:
			if item.searchesX() && declared.declares(BuiltinXSearch) {
				postSearches++
			}
		}
	}
	if response.Usage != nil && response.Usage.ServerTools != nil {
		receipt = response.Usage.ServerTools.receipt()
		receipt.addImages(response, images, declared)
		return receipt
	}
	receipt.addUncountedPosts(postSearches)

	search := BuiltinWebSearch
	if declared.declares(BuiltinWebSearchPreview) {
		search = BuiltinWebSearchPreview
	}
	if usage := response.ToolUsage; usage != nil && usage.WebSearch != nil && usage.WebSearch.NumRequests != nil {
		searches = *usage.WebSearch.NumRequests
		receipt.SearchesReported = true
	}
	receipt.addCall(search, searches)

	sessions := int64(1)
	if elapsed := response.CompletedAt - response.CreatedAt; response.CreatedAt > 0 && elapsed > containerSessionSeconds {
		sessions = int64(math.Ceil(elapsed / containerSessionSeconds))
	}
	for _, container := range containers {
		reason := EstimateContainerSession
		if container.gigabytes == 0 {
			reason = EstimateContainerSize
		}
		receipt.addSession(ContainerToolName(container.tool, container.gigabytes), sessions, reason)
	}
	receipt.addImages(response, images, declared)
	return receipt
}

// hostedContainer is one distinct container used by a response.
type hostedContainer struct {
	tool      string
	gigabytes int
}

// addContainer records a container once per response. Parameters: containers is
// keyed by container ID, or by tool when the item names none; tool used it, id is
// its ID, and declared supplies its size.
func addContainer(containers map[string]hostedContainer, tool, id string, declared hostedDeclarations) {
	key := id
	if key == "" {
		key = "tool:" + tool
	}
	if _, seen := containers[key]; seen {
		return
	}
	size := 0
	for _, declaration := range declared.tools {
		if declaration.Tool != tool {
			continue
		}
		if declaration.Gigabytes == 0 {
			// The declaration names an existing container of unknown size.
			size = 0
			break
		}
		size = max(size, declaration.Gigabytes)
	}
	containers[key] = hostedContainer{tool: tool, gigabytes: knownContainers.resolve(id, size)}
}

// shellRunsAtCaller reports whether a shell call ran on the caller's machine.
// Parameters: item is the call; when it names no environment, declared decides,
// because hosted declarations never include a local shell.
func shellRunsAtCaller(item hostedItem, declared hostedDeclarations) bool {
	if item.Environment != nil && item.Environment.Type != "" {
		return item.Environment.Type == "local"
	}
	return declared.known && !declared.declares(BuiltinShell)
}

// addImages records the image generation of a response. Parameters: response
// supplies the token receipt, calls the image items, and declared the image
// model. A receipt without tokens is replaced by a per-image estimate.
func (r *HostedToolReceipt) addImages(response hostedResponse, calls []hostedItem, declared hostedDeclarations) {
	var tool HostedImageUse
	seen := false
	for _, declaration := range declared.tools {
		if declaration.Tool != BuiltinImageGeneration {
			continue
		}
		if seen && declaration.Image != tool {
			// The receipt does not say which declaration ran.
			tool = HostedImageUse{Model: costliestImageModel}
			break
		}
		tool, seen = declaration.Image, true
	}
	if response.ToolUsage != nil && response.ToolUsage.ImageGen != nil {
		usage := response.ToolUsage.ImageGen
		if usage.InputTokens > 0 || usage.OutputTokens > 0 {
			r.Images = append(r.Images, HostedImageUse{Model: tool.Model, Images: int64(max(len(calls), 1)), Tokens: &HostedImageTokens{
				Input: usage.InputTokens, InputText: usage.Input.Text, InputImage: usage.Input.Image,
				Cached: usage.CachedTokens, CachedText: usage.Cached.Text, CachedImage: usage.Cached.Image, Output: usage.OutputTokens,
			}})
			return
		}
	}
	for _, call := range calls {
		if response.ToolUsage != nil && response.ToolUsage.ImageGen != nil && call.Status == "failed" {
			// The provider reports zero usage for a call that made no image.
			continue
		}
		use := HostedImageUse{Model: tool.Model, Images: 1, Size: firstNonEmpty(call.Size, tool.Size), Quality: firstNonEmpty(call.Quality, tool.Quality)}
		r.Images = append(r.Images, use)
		r.estimate(BuiltinImageGeneration, EstimateImageTokens)
	}
}

// firstNonEmpty returns the first non-empty value, or empty.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
