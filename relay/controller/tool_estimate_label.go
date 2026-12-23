package controller

import (
	"slices"
	"strings"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// toolEstimateMetadata labels a charge that includes tool uses the provider did not
// report, so an operator can tell an upper bound from a measured charge. Parameters:
// metadata is the consume log's, which is not changed, and summary holds the tool
// charges, or nil. Returns: metadata, or a labelled copy that lists the tools.
func toolEstimateMetadata(metadata model.LogMetadata, summary *model.ToolUsageSummary) model.LogMetadata {
	if summary == nil {
		return metadata
	}
	var estimated []string
	for _, entry := range summary.Entries {
		if reason, ok := strings.CutPrefix(entry.Source, tooling.EstimateSourcePrefix); ok && entry.Cost > 0 {
			estimated = append(estimated, entry.Tool+": "+reason)
		}
	}
	if len(estimated) == 0 {
		return metadata
	}
	slices.Sort(estimated)
	out := cloneLogMetadata(metadata)
	out["billing_estimated"] = true
	out[model.LogMetadataKeyEstimatedCharge] = true
	out["billing_estimated_tools"] = slices.Compact(estimated)
	return out
}
