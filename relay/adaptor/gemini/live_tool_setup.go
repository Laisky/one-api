package gemini

import (
	"encoding/json"
	"strconv"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/realtime"
)

// liveMaxTools bounds both the tools and the functions of a declaration.
const liveMaxTools = 256

// liveHostedTools maps the tools that Google runs itself to their canonical names, which
// select their prices.
var liveHostedTools = map[string]string{
	"googleSearch":          realtime.HostedWebSearch,
	"googleSearchRetrieval": realtime.HostedWebSearch,
	"enterpriseWebSearch":   realtime.HostedEnterpriseSearch,
	"googleMaps":            realtime.HostedMaps,
	"codeExecution":         realtime.HostedCodeExecution,
	"urlContext":            realtime.HostedURLContext,
	"retrieval":             realtime.HostedRetrieval,
}

// liveDeclaredTool is a tool that Google runs itself: the field that declares it and its
// canonical name.
type liveDeclaredTool struct{ path, name string }

// prepareLiveTools preserves function schemas while enforcing the model's tool contract.
// Parameters: path names the list for refusals, raw is the list and async means that the
// model waits for no function (see liveNeedsAsyncFunctions). Returns: native tool
// declarations and the declared tools that Google runs itself, which admitLiveTools must
// still allow, or a refusal.
func prepareLiveTools(path string, raw json.RawMessage, async bool) (json.RawMessage, []liveDeclaredTool, error) {
	normalized, err := (&liveMessage{fields: liveToolMessage.fields, refused: liveToolMessage.refused, repeated: true}).normalize(path, raw)
	if err != nil {
		return nil, nil, err
	}
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(normalized, &tools); err != nil || len(tools) > liveMaxTools {
		return nil, nil, refuseLive(path, "must be a list of at most 256 tools")
	}
	total := 0
	var hosted []liveDeclaredTool
	for i, tool := range tools {
		at := path + "[" + strconv.Itoa(i) + "]"
		declared := 0
		for field, value := range tool {
			if string(value) == "null" {
				continue
			}
			declared++
			if name, ok := liveHostedTools[field]; ok {
				hosted = append(hosted, liveDeclaredTool{path: at + "." + field, name: name})
			}
		}
		if declared == 0 {
			return nil, nil, refuseLive(at, "names no tool")
		}
		if tool["functionDeclarations"] == nil {
			continue
		}
		functions, err := prepareLiveFunctions(at+".functionDeclarations", tool["functionDeclarations"], async)
		if err != nil {
			return nil, nil, err
		}
		if total += functions.count; total > liveMaxTools {
			return nil, nil, refuseLive(path, "declares more than 256 functions")
		}
		tool["functionDeclarations"] = functions.encoded
	}
	result, err := json.Marshal(tools)
	return result, hosted, errors.Wrap(err, "encode Live tools")
}

// liveFunctions is one validated list of function declarations.
type liveFunctions struct {
	encoded json.RawMessage
	count   int
}

// prepareLiveFunctions validates the functions that the caller runs. Parameters: path
// names the list for refusals, raw is the list and async makes every function NON_BLOCKING.
// Returns: the declarations, or a refusal of a function that must block.
func prepareLiveFunctions(path string, raw json.RawMessage, async bool) (*liveFunctions, error) {
	var functions []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &functions); err != nil || len(functions) == 0 {
		return nil, refuseLive(path, "must be a nonempty list")
	}
	for i, function := range functions {
		var name string
		if function == nil || json.Unmarshal(function["name"], &name) != nil || name == "" || len(name) > 1024 {
			return nil, refuseLive(path+"["+strconv.Itoa(i)+"].name", "is missing or invalid")
		}
		if async {
			if behavior, exists := function["behavior"]; exists {
				var value string
				if json.Unmarshal(behavior, &value) != nil || value != "NON_BLOCKING" {
					return nil, refuseLive(path+"["+strconv.Itoa(i)+"].behavior", "must be NON_BLOCKING for a model that reasons in the background")
				}
			}
			function["behavior"] = json.RawMessage(`"NON_BLOCKING"`)
		}
	}
	encoded, err := json.Marshal(functions)
	if err != nil {
		return nil, errors.Wrap(err, "encode Live function declarations")
	}
	return &liveFunctions{encoded: encoded, count: len(functions)}, nil
}

// newLiveToolPlan returns the plan of a session without tools. Parameters: model is the
// mapped model, whose generation decides the unit of Google's grounding prices.
func newLiveToolPlan(model string) *realtime.GeminiToolPlan {
	return realtime.NewGeminiToolPlan(geminiOpenaiCompatible.GeminiGroundsPerPrompt(model))
}

// admitLiveTools applies the channel's tool policy and prices to the tools that Google
// runs itself. Nothing is declared unless every tool is admitted. Parameters: gate is the
// session's budget, plan receives the tools and tools are the declared ones. Returns: a
// refusal that names the tool.
func admitLiveTools(gate realtime.SpendGate, plan *realtime.GeminiToolPlan, tools []liveDeclaredTool) error {
	if len(tools) == 0 {
		return nil
	}
	policy, ok := gate.(realtime.HostedToolGate)
	if !ok {
		return refuseLive(tools[0].path, "cannot be billed by this session")
	}
	prices := make([]int64, len(tools))
	for i, tool := range tools {
		price, err := policy.AdmitHostedTool(tool.name)
		switch {
		case errors.Is(err, realtime.ErrHostedToolUnpriced):
			return refuseLive(tool.path, "has no price on this channel")
		case err != nil:
			return refuseLive(tool.path, "is not allowed on this channel")
		}
		prices[i] = price
	}
	for i, tool := range tools {
		plan.Declare(tool.name, prices[i])
	}
	return nil
}

// liveBlockingFunctions lists the functions the provider waits for before it
// continues the requesting turn. Parameters: setup is the model-pinned setup
// frame forwarded upstream. Returns: names explicitly declared BLOCKING. Keys
// are read exactly, as the provider reads them. Any other declaration (absent,
// UNSPECIFIED, NON_BLOCKING, an unknown value, or a name declared twice with
// different behaviors) is non-blocking, so its result is never assumed to be
// consumed by the turn that requested it: the default differs by model
// (Gemini 3.8 Live defaults to NON_BLOCKING, the API reference to BLOCKING).
func liveBlockingFunctions(setup []byte) map[string]bool {
	var root, frame map[string]json.RawMessage
	if json.Unmarshal(setup, &root) != nil || json.Unmarshal(root["setup"], &frame) != nil {
		return map[string]bool{}
	}
	return liveBlockingTools(frame["tools"])
}

// liveBlockingTools is liveBlockingFunctions for a list of tools. Parameters: raw is the
// normalized list. Returns: the names.
func liveBlockingTools(raw json.RawMessage) map[string]bool {
	blocking, nonBlocking := make(map[string]bool), make(map[string]bool)
	var tools []map[string]json.RawMessage
	if json.Unmarshal(raw, &tools) != nil {
		return blocking
	}
	for _, tool := range tools {
		var functions []map[string]json.RawMessage
		if json.Unmarshal(tool["functionDeclarations"], &functions) != nil {
			continue
		}
		for _, function := range functions {
			var name string
			if json.Unmarshal(function["name"], &name) != nil || name == "" {
				continue
			}
			if liveBehaviorBlocks(function["behavior"]) {
				blocking[name] = true
			} else {
				nonBlocking[name] = true
			}
		}
	}
	for name := range nonBlocking {
		delete(blocking, name)
	}
	return blocking
}

// liveBehaviorBlocks reports whether a FunctionDeclaration behavior value is
// explicitly blocking. Parameters: raw is the exact "behavior" value, nil when
// absent. Returns: true only for the BLOCKING enum name or its number (1).
func liveBehaviorBlocks(raw json.RawMessage) bool {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		return name == "BLOCKING"
	}
	var number json.Number
	return json.Unmarshal(raw, &number) == nil && number.String() == "1"
}
