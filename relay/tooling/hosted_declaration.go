package tooling

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common"
)

// containerSizes maps the documented memory_limit values to gigabytes.
// https://developers.openai.com/api/docs/guides/tools-code-interpreter#containers
var containerSizes = map[string]int{"1g": 1, "4g": 4, "16g": 16, "64g": 64}

// hostedToolWire is the billing view of one declared Responses tool.
type hostedToolWire struct {
	Type        string          `json:"type"`
	Container   json.RawMessage `json:"container"`
	Environment json.RawMessage `json:"environment"`
	Model       string          `json:"model"`
	Size        string          `json:"size"`
	Quality     string          `json:"quality"`
}

// containerWire is a code interpreter container or a shell environment.
type containerWire struct {
	Type        string  `json:"type"`
	MemoryLimit *string `json:"memory_limit"`
	ContainerID string  `json:"container_id"`
}

// hostedDeclaration is one declared provider-hosted tool.
type hostedDeclaration struct {
	// Tool is the canonical name, or BuiltinWebSearchPreview.
	Tool string
	// Gigabytes is the container memory, zero when the declaration names an
	// existing container and therefore not its size.
	Gigabytes int
	// ContainerID is the existing container the declaration names.
	ContainerID string
	// Image describes image_generation.
	Image HostedImageUse
}

// key returns the price name of one unit of the declared tool.
func (d hostedDeclaration) key() string {
	if d.Tool == BuiltinCodeInterpreter || d.Tool == BuiltinShell {
		return ContainerToolName(d.Tool, d.Gigabytes)
	}
	return d.Tool
}

// HostedToolKeys lists the price names of the provider-hosted tools in a
// Responses tools array, for PriceHostedToolCalls. AdmitHostedTools takes the
// declared types, not these names. Parameters: tools is the raw array; empty and
// null hold no tools. Returns: distinct names in declaration order, such as
// web_search, code_interpreter or shell_16g. Tools that run at the caller or cost
// only tokens are left out, including a shell with a local environment. A
// declaration that names an existing container does not state its size and is
// listed as the largest one. An unknown tool type, an undocumented memory_limit
// or container type, or a repeated or case-varied key is a client-facing error.
func HostedToolKeys(tools json.RawMessage) ([]string, error) {
	declared, err := declaredHostedTools(tools)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(declared))
	for _, tool := range declared {
		if key := tool.key(); !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// declaredHostedTools decodes the provider-hosted tools of a raw tools array.
// Parameters: tools is the array, empty or null when there is none. Returns: the
// hosted declarations, or a client-facing error as described on HostedToolKeys.
func declaredHostedTools(tools json.RawMessage) ([]hostedDeclaration, error) {
	if raw := bytes.TrimSpace(tools); len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(tools, &entries); err != nil {
		return nil, errors.Wrap(err, "tools must be an array")
	}
	var declared []hostedDeclaration
	for _, entry := range entries {
		var wire hostedToolWire
		if err := decodeUnambiguous(entry, &wire); err != nil {
			return nil, errors.Wrap(err, "decode tool declaration")
		}
		declaration, hosted, err := wire.hosted()
		if err != nil {
			return nil, err
		}
		if hosted {
			declared = append(declared, declaration)
		}
	}
	return declared, nil
}

// hosted interprets one declaration. It takes no parameters. Returns: the hosted
// tool, whether the provider runs it, and an error for a declaration whose
// charge the gateway cannot determine.
func (w hostedToolWire) hosted() (hostedDeclaration, bool, error) {
	kind, canonical := ClassifyResponseTool(w.Type)
	if kind == ResponseToolUnmetered || (kind == ResponseToolUnknown && w.Type == "") {
		// An untyped entry is a function in the legacy flat shape.
		return hostedDeclaration{}, false, nil
	}
	if kind == ResponseToolUnknown {
		return hostedDeclaration{}, false, UnsupportedToolError(w.Type)
	}
	declaration := hostedDeclaration{Tool: canonical}
	var raw json.RawMessage
	switch canonical {
	case BuiltinWebSearch:
		if isWebSearchPreviewType(w.Type) {
			declaration.Tool = BuiltinWebSearchPreview
		}
		return declaration, true, nil
	case BuiltinImageGeneration:
		declaration.Image = HostedImageUse{Model: w.Model, Size: w.Size, Quality: w.Quality}
		return declaration, true, nil
	case BuiltinCodeInterpreter:
		raw = w.Container
	case BuiltinShell:
		raw = w.Environment
	default:
		return declaration, true, nil
	}

	declaration.Gigabytes = 1
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return declaration, true, nil
	}
	if raw[0] == '"' {
		declaration.Gigabytes = 0
		return declaration, true, errors.Wrapf(json.Unmarshal(raw, &declaration.ContainerID), "decode %s container", canonical)
	}
	var container containerWire
	if err := decodeUnambiguous(raw, &container); err != nil {
		return hostedDeclaration{}, false, errors.Wrapf(err, "decode %s container", canonical)
	}
	switch container.Type {
	case "local":
		if canonical == BuiltinShell {
			return hostedDeclaration{}, false, nil
		}
	case "container_reference":
		declaration.Gigabytes, declaration.ContainerID = 0, container.ContainerID
		return declaration, true, nil
	case "auto", "container_auto":
		if container.MemoryLimit == nil {
			return declaration, true, nil
		}
		size, ok := containerSizes[*container.MemoryLimit]
		if !ok {
			return hostedDeclaration{}, false, errors.Wrapf(ErrBuiltinToolBillingUnsupported,
				"tool %s memory_limit %q has no published price; use 1g, 4g, 16g or 64g", canonical, *container.MemoryLimit)
		}
		declaration.Gigabytes = size
		return declaration, true, nil
	}
	return hostedDeclaration{}, false, errors.Wrapf(ErrBuiltinToolBillingUnsupported, "tool %s container type %q has no supported billing path", canonical, container.Type)
}

// decodeUnambiguous decodes a JSON object after refusing repeated or case-varied
// spellings of v's fields, which the provider could read differently. Parameters:
// raw is the object and v the target struct pointer. Returns: a decoding error.
func decodeUnambiguous(raw json.RawMessage, v any) error {
	if err := common.ValidateUnambiguousJSONRootKeys(raw, v); err != nil {
		return errors.Wrap(err, "validate keys")
	}
	return errors.Wrap(json.Unmarshal(raw, v), "decode")
}
