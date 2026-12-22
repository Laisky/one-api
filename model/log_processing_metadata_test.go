package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAppendProcessingMetadata proves standard requests keep their metadata and
// that a priced tier and 12-hour writes are added without mutating the input.
func TestAppendProcessingMetadata(t *testing.T) {
	t.Parallel()
	require.Nil(t, AppendProcessingMetadata(nil, ProcessingLogDetail{Multiplier: 1}))
	input := AppendCacheWriteTokensMetadata(nil, 10, 0)
	require.Equal(t, input, AppendProcessingMetadata(input, ProcessingLogDetail{Multiplier: 1}))

	got := AppendProcessingMetadata(input, ProcessingLogDetail{ServiceTier: "priority", Multiplier: 2.2, CacheWrite12hTokens: 7})
	require.Equal(t, LogMetadata{
		LogMetadataKeyServiceTier: "priority", LogMetadataKeyProcessingMultiplier: 2.2,
		LogMetadataKeyCacheWriteTokens: map[string]any{LogMetadataKeyCacheWrite5m: 10, LogMetadataKeyCacheWrite12h: 7},
	}, got)
	require.Equal(t, LogMetadata{LogMetadataKeyCacheWriteTokens: map[string]any{LogMetadataKeyCacheWrite5m: 10}}, input)
}
