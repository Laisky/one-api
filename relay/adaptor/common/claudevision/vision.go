// Package claudevision defines network-free image reservation policies.
package claudevision

import "strings"

// HighResolutionMaxImageTokens is a reservation allowance for one high-resolution image
// (2,576 px on the long edge), not its measured usage. Final billing must use the
// upstream token receipt.
// Sources:
//   - https://platform.claude.com/docs/en/models/sonnet-5-5/migration-guide
//   - https://platform.claude.com/docs/en/build-with-claude/vision
const HighResolutionMaxImageTokens = 4784

// highResolutionReservationModels lists native model IDs whose migration guides
// document the high-resolution image tier (up to 4,784 tokens per image).
// Sources (verified 2026-12-21):
//   - https://platform.claude.com/docs/en/models/opus-5-6/migration-guide
//   - https://platform.claude.com/docs/en/models/sonnet-5-6/migration-guide
var highResolutionReservationModels = map[string]struct{}{
	"claude-sonnet-5-5": {},
	"claude-opus-5-6":   {},
	"claude-sonnet-5-6": {},
}

// UsesHighResolutionImageReservation reports whether name is a documented native
// model ID that reserves HighResolutionMaxImageTokens per image. Matching ignores
// casing and surrounding whitespace; unknown names and separately hosted model
// namespaces retain their own policies. Parameters: name is a requested or
// mapped model ID. Returns: true for listed models only.
func UsesHighResolutionImageReservation(name string) bool {
	_, ok := highResolutionReservationModels[strings.ToLower(strings.TrimSpace(name))]
	return ok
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
