package openai

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCountImageTokens checks the base and tile prices of the model families, and that a
// large image is first scaled into 2048 px and to a shortest side of 768 px.
func TestCountImageTokens(t *testing.T) {
	old := getImageSizeFn
	defer func() { getImageSizeFn = old }()
	for _, tc := range []struct {
		model, detail string
		width, height int
		want          int
	}{
		{"gpt-4.1", "high", 1024, 1024, 4*170 + 85},
		{"gpt-4.1", "high", 2048, 4096, 6*170 + 85},
		{"gpt-4.1", "low", 0, 0, 85},
		{"gpt-4o-mini", "low", 0, 0, 2833},
		{"gpt-5-chat-latest", "high", 1024, 1024, 4*140 + 70},
		{"o3", "high", 1024, 1024, 4*150 + 75},
		{"computer-use-preview", "high", 1024, 1024, 4*129 + 65},
	} {
		getImageSizeFn = func(string) (int, int, error) { return tc.width, tc.height, nil }
		got, err := CountImageTokens("https://example.com/img.jpg", tc.detail, tc.model)
		require.NoError(t, err, tc)
		require.Equal(t, tc.want, got, tc)
	}
}
