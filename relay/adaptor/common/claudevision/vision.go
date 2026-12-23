// Package claudevision defines network-free image reservation policies.
package claudevision

import "github.com/Laisky/one-api/relay/model"

// Published maximum visual tokens of one image, verified 2026-12-21 at
// https://platform.claude.com/docs/en/build-with-claude/vision. They are
// reservation allowances, not measured usage: final billing uses the provider's
// token receipt.
const (
	// HighResolutionMaxImageTokens applies to Claude 4.7 and later models
	// (2,576 px on the long edge).
	HighResolutionMaxImageTokens = 4784
	// StandardMaxImageTokens applies to every earlier model.
	StandardMaxImageTokens = 1568
)

// UsesHighResolutionImageReservation reports whether name is a Claude model of
// the high-resolution tier, "Claude 4.7 and later", in any spelling that the
// first-party API, Bedrock, Vertex or Foundry use. Names without a release and
// separately hosted model namespaces keep their own policies. Parameters: name is
// a requested or mapped model ID.
func UsesHighResolutionImageReservation(name string) bool {
	return model.ClaudeVersionAtLeast(name, 4, 7)
}

// CountNativeImages counts image blocks, including images inside tool-result content.
// It does not inspect opaque tool inputs, schema properties, or image payload bytes.
func CountNativeImages(content any) int {
	switch value := content.(type) {
	case []any:
		count := 0
		for _, block := range value {
			count += CountNativeImages(block)
		}
		return count
	case map[string]any:
		kind, _ := value["type"].(string)
		switch kind {
		case "image":
			if source, ok := value["source"].(map[string]any); ok && len(source) > 0 {
				return 1
			}
		case "tool_result", "search_result":
			return CountNativeImages(value["content"])
		}
	}
	return 0
}
