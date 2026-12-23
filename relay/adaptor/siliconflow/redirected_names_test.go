package siliconflow

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRedirectedNamesCostTheirTarget proves that a name which SiliconFlow serves with
// another model has that model's price. Sources read on 2026-12-22:
// https://docs.siliconflow.cn/docs/release-notes/overview and
// https://docs.siliconflow.com/en/release-notes/overview
func TestRedirectedNamesCostTheirTarget(t *testing.T) {
	for name, target := range map[string]string{
		"deepseek-ai/DeepSeek-V3.2-Exp": "deepseek-ai/DeepSeek-V3.2",
		"moonshotai/Kimi-K2.5":          "moonshotai/Kimi-K2.6",
		"zai-org/GLM-5":                 "zai-org/GLM-5.1",
	} {
		old, listed := ModelRatios[name]
		require.True(t, listed, name)
		current, listed := ModelRatios[target]
		require.True(t, listed, target)
		require.InDelta(t, current.Ratio, old.Ratio, 1e-12, name)
		require.InDelta(t, current.CachedInputRatio, old.CachedInputRatio, 1e-12, name)
		require.InDelta(t, current.CompletionRatio, old.CompletionRatio, 1e-12, name)
	}
}
