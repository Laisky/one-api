package controller

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// responseWSToolPolicy snapshots whose whitelist and prices govern the hosted
// tools of a socket, so the proxy goroutines never read the request context.
// Parameters: c and meta are the handshake's. Returns: the policy.
func responseWSToolPolicy(c *gin.Context, meta *metalib.Meta) tooling.HostedToolPolicy {
	provider := resolvePricingAdaptor(meta)
	policy := tooling.HostedToolPolicy{ChannelType: meta.ChannelType, Provider: provider, At: meta.StartTime,
		Residency: adaptor.ModelResidency(provider, meta)}
	if raw, ok := c.Get(ctxkey.ChannelModel); ok {
		if record, ok := raw.(*model.Channel); ok && record != nil {
			policy.Channel = &model.Channel{Id: record.Id, Type: record.Type, Config: record.Config, ModelConfigs: record.ModelConfigs}
		}
	}
	return policy
}

// readResponseWSTools returns the tools that one client frame declares, once the tools in
// its input history are admitted. A frame this gateway cannot read could still start paid
// work upstream, so it is an error. Parameter frame is the original client frame. Returns:
// the raw array, possibly absent, whether the frame starts a response, and the refusal.
func readResponseWSTools(frame []byte) (json.RawMessage, bool, error) {
	var event struct {
		Type  string          `json:"type"`
		Tools json.RawMessage `json:"tools"`
		Input json.RawMessage `json:"input"`
	}
	if err := common.ValidateUnambiguousJSONRootKeys(frame, event); err != nil {
		return nil, false, errors.Wrap(err, "validate response websocket tool keys")
	}
	if err := json.Unmarshal(frame, &event); err != nil {
		return nil, false, errors.Wrap(err, "decode response websocket frame")
	}
	if event.Type != "response.create" {
		return nil, false, nil
	}
	items, err := openai.InspectResponseToolSearchInput(event.Input)
	if err != nil {
		return nil, false, errors.Wrap(err, "inspect response websocket discovery history")
	}
	return event.Tools, true, validateResponseToolSearchItems(items)
}

// admitResponseWSTools applies the native HTTP tool policy to one client frame
// before anything is reserved or forwarded. Parameters: ctx carries request
// correlation, source is the socket's policy, modelName the pinned provider model
// and frame the original client frame. Returns: the client error code and the reason
// of a refusal; a frame that starts no response is admitted.
func admitResponseWSTools(ctx context.Context, source tooling.HostedToolPolicy, modelName string, frame []byte) (string, error) {
	declared, create, err := readResponseWSTools(frame)
	if err != nil {
		return toolBillingUnsupportedCode, err
	}
	if !create {
		return "", nil
	}
	tools, err := decodeResponseWSTools(declared)
	if err != nil {
		return toolBillingUnsupportedCode, err
	}
	return admitNativeResponseTools(ctx, source, modelName, tools, declared)
}

// decodeResponseWSTools reads the declared tools of a frame for admission. Only
// tools whose definition decides admission are decoded in full: the frame is
// forwarded unchanged, so provider options this gateway does not model must not
// make it refuse the frame. Parameters: raw is the tools array, possibly absent.
// Returns: one entry per tool, or an error for an unreadable array.
func decodeResponseWSTools(raw json.RawMessage) ([]openai.ResponseAPITool, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, errors.Wrap(err, "decode response websocket tools")
	}
	tools := make([]openai.ResponseAPITool, 0, len(entries))
	for _, entry := range entries {
		var tool openai.ResponseAPITool
		var shape struct {
			Type  string          `json:"type"`
			Tools json.RawMessage `json:"tools"`
		}
		if err := json.Unmarshal(entry, &shape); err != nil {
			return nil, errors.Wrap(err, "decode response websocket tool")
		}
		switch strings.ToLower(strings.TrimSpace(shape.Type)) {
		case "", "function", "custom", "namespace", "tool_search":
		default:
			if len(shape.Tools) == 0 {
				tools = append(tools, openai.ResponseAPITool{Type: shape.Type})
				continue
			}
		}
		if err := json.Unmarshal(entry, &tool); err != nil {
			return nil, errors.Wrap(err, "decode response websocket tool")
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

// responseWSHostedTools meters the hosted tools of one socket. Its observers are
// safe for the proxy goroutines; settle runs after both have drained.
type responseWSHostedTools struct {
	policy    tooling.HostedToolPolicy
	model     string
	collector *tooling.HostedToolCollector
}

// newResponseWSHostedTools prepares the tool meter of a socket. Parameters: c and
// meta are the handshake's. Returns: the meter, inert for an upstream whose tools
// another receipt contract charges.
func newResponseWSHostedTools(c *gin.Context, meta *metalib.Meta) *responseWSHostedTools {
	meter := &responseWSHostedTools{policy: responseWSToolPolicy(c, meta), model: meta.ActualModelName}
	if !deepseekcompat.UsesDeepSeekToolReceiptContract(meta) {
		meter.collector = tooling.NewHostedToolCollector(nil)
	}
	return meter
}

// declare records the tools of a create frame about to be dispatched. Parameters:
// frame is the outbound frame. Returns: nothing.
func (m *responseWSHostedTools) declare(frame []byte) {
	if m.collector == nil {
		return
	}
	var create struct {
		Tools json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(frame, &create); err != nil {
		return
	}
	if len(create.Tools) == 0 {
		create.Tools = json.RawMessage(`[]`)
	}
	m.collector.Declare(create.Tools)
}

// observe inspects one provider event. Parameters: event is the frame as
// received. Returns: nothing.
func (m *responseWSHostedTools) observe(event []byte) {
	if m.collector != nil {
		m.collector.ObserveEvent(event)
	}
}

// settle adds the charge of every observed hosted tool to usage and leaves the
// breakdown for the consume log. It must run on the request goroutine after both
// proxy directions have drained. Parameters: c is the request context and usage
// the socket's usage. Returns: nothing.
func (m *responseWSHostedTools) settle(c *gin.Context, usage *relaymodel.Usage) {
	if m.collector == nil {
		return
	}
	receipt, _ := m.collector.Receipt()
	if summary := tooling.ApplyHostedToolReceipt(gmw.Ctx(c), m.policy, m.model, receipt, usage); summary != nil {
		c.Set(ctxkey.ToolInvocationSummary, summary)
	}
}
