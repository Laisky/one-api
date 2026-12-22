package xunfei

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestDefaultSearchIsSwitchedOff proves that a request to each Spark model which searches
// by default says that it wants no search, and that other models get no setting.
func TestDefaultSearchIsSwitchedOff(t *testing.T) {
	for name := range ModelRatios {
		domain := apiVersion2domain(parseAPIVersionByModelName(name))
		body, err := json.Marshal(requestOpenAI2Xunfei(model.GeneralOpenAIRequest{Messages: []model.Message{{Role: "user", Content: "hi"}}}, "app", domain))
		require.NoError(t, err)
		require.Contains(t, string(body), `"tools":[{"type":"web_search","web_search":{"enable":false}}]`, name)
	}
	body, err := json.Marshal(requestOpenAI2Xunfei(model.GeneralOpenAIRequest{}, "app", "x1"))
	require.NoError(t, err)
	require.NotContains(t, string(body), "web_search")
}
