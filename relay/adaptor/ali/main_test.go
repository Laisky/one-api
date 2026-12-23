package ali

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

func float64PtrAli(v float64) *float64 {
	return &v
}

func TestConvertRequestClampsTopP(t *testing.T) {
	t.Parallel()
	req := model.GeneralOpenAIRequest{
		Model: "qwen-plus-internet",
		TopP:  float64PtrAli(1.5),
	}

	converted, err := ConvertRequest(req)
	require.NoError(t, err)
	require.NotNil(t, converted.Parameters.TopP, "expected TopP to be populated")

	diff := math.Abs(*converted.Parameters.TopP - 0.9999)
	require.LessOrEqual(t, diff, 1e-9, "expected TopP to be clamped to 0.9999, got %v", *converted.Parameters.TopP)
}

func TestConvertRequestLeavesNilTopPUnchanged(t *testing.T) {
	t.Parallel()
	req := model.GeneralOpenAIRequest{
		Model: "qwen-plus",
	}

	converted, err := ConvertRequest(req)
	require.NoError(t, err)
	require.Nil(t, converted.Parameters.TopP, "expected TopP to remain nil when not provided")
}
