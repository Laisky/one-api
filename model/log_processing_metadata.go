package model

import "maps"

// ProcessingLogDetail describes how a request was processed when that changed its
// price, so an auditor can reproduce the charge from the consume log.
type ProcessingLogDetail struct {
	// ServiceTier is the billed processing tier; empty means the standard one.
	ServiceTier string
	// Multiplier is the combined factor over the standard token rates; zero and
	// one both mean the standard rates.
	Multiplier float64
	// CacheWrite12hTokens counts prompt-cache writes with a 12-hour lifetime.
	CacheWrite12hTokens int
}

// AppendProcessingMetadata adds the processing facts of one settled request to its
// consume-log metadata. Parameters: metadata may be nil and is not mutated, and
// detail holds the billed facts. Returns: metadata itself when every fact is
// standard, otherwise a copy with the additions.
func AppendProcessingMetadata(metadata LogMetadata, detail ProcessingLogDetail) LogMetadata {
	scaled := detail.Multiplier > 0 && detail.Multiplier != 1
	if detail.ServiceTier == "" && !scaled && detail.CacheWrite12hTokens <= 0 {
		return metadata
	}
	out := CloneLogMetadata(metadata)
	if out == nil {
		out = LogMetadata{}
	}
	if detail.ServiceTier != "" {
		out[LogMetadataKeyServiceTier] = detail.ServiceTier
	}
	if scaled {
		out[LogMetadataKeyProcessingMultiplier] = detail.Multiplier
	}
	if detail.CacheWrite12hTokens > 0 {
		writes := map[string]any{}
		if existing, ok := out[LogMetadataKeyCacheWriteTokens].(map[string]any); ok {
			maps.Copy(writes, existing)
		}
		writes[LogMetadataKeyCacheWrite12h] = detail.CacheWrite12hTokens
		out[LogMetadataKeyCacheWriteTokens] = writes
	}
	return out
}
