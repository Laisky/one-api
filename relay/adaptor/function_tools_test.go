package adaptor

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestRefuseFunctionTools checks which Chat requests need function calling.
func TestRefuseFunctionTools(t *testing.T) {
	tools := []model.Tool{{Type: "function", Function: &model.Function{Name: "lookup"}}}
	for _, test := range []struct {
		name    string
		request *model.GeneralOpenAIRequest
		refused bool
	}{
		{"nil", nil, false},
		{"plain", &model.GeneralOpenAIRequest{Messages: []model.Message{{Role: "user", Content: "q"}}}, false},
		{"offered", &model.GeneralOpenAIRequest{Tools: tools}, true},
		{"offered and forbidden", &model.GeneralOpenAIRequest{Tools: tools, ToolChoice: " None "}, false},
		{"provider-run tool", &model.GeneralOpenAIRequest{Tools: []model.Tool{{Type: "web_search"}}}, false},
		{"legacy functions", &model.GeneralOpenAIRequest{Functions: []model.Function{{Name: "lookup"}}}, true},
		{"call in the history", &model.GeneralOpenAIRequest{ToolChoice: "none", Messages: []model.Message{{Role: "assistant", ToolCalls: tools}}}, true},
		{"result in the history", &model.GeneralOpenAIRequest{Messages: []model.Message{{Role: "tool", Content: "sunny"}}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := RefuseFunctionTools(test.request, "Example v1")
			if !test.refused {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "Example v1")
			refusal := IsUnbillableRequestControl(err)
			require.True(t, refusal, "the refusal must reach the client as HTTP 400")
		})
	}
}
