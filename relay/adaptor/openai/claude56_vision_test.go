package openai

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestClaude56ImageReservation checks that Claude 5.6 admission reserves the
// documented high-resolution allowance (4,784 tokens) for each image and file
// part without fetching the image, as Sonnet 5.5 already does. It takes a test
// handle and returns nothing.
func TestClaude56ImageReservation(t *testing.T) {
	original := getImageSizeFn
	calls := 0
	getImageSizeFn = func(string) (int, int, error) { calls++; return 2000, 1500, nil }
	t.Cleanup(func() { getImageSizeFn = original })
	for _, name := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		got, err := CountImageTokens("https://image.invalid/test.png", "low", name)
		require.NoError(t, err)
		require.Equal(t, 4784, got, name)
		for _, content := range []any{
			[]any{map[string]any{"type": "file", "file_id": "image-test"}},
			[]any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://image.invalid/test.png"}}},
		} {
			plain := []model.Message{{Role: "user", Content: []any{}}}
			image := []model.Message{{Role: "user", Content: content}}
			require.Equal(t, 4784, CountTokenMessages(context.Background(), image, name)-CountTokenMessages(context.Background(), plain, name), name)
		}
	}
	require.Zero(t, calls)
}
