package controller

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/tooling"
)

// admitXAIResponsesOnlyRequest refuses unsupported multiple-choice sampling
// before quota admission. Other native Responses controls keep their shared
// validation and wire normalization; an omitted n or explicit n=1 is valid.
func admitXAIResponsesOnlyRequest(c *gin.Context, m *meta.Meta) error {
	if !adaptor.IsXAIResponsesOnlyModel(m) {
		return nil
	}
	raw, err := common.GetRequestBody(c)
	if err != nil {
		return errors.Wrap(err, "read Grok 5 Beta request")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return errors.New("Grok 5 Beta requires a JSON Responses request")
	}
	for key, value := range fields {
		if !strings.EqualFold(key, "n") {
			continue
		}
		var n int
		if err := json.Unmarshal(value, &n); err != nil || n != 1 {
			return errors.New("Grok 5 Beta supports only one sampled response per request")
		}
	}
	return nil
}

// xaiBetaIgnoresOutputLimit reports the documented Grok 5 Beta exception:
// the requested max_output_tokens does not cap hosted tool or file requests.
// It does not affect client-side function calls or other native models.
func xaiBetaIgnoresOutputLimit(m *meta.Meta, request *openai.ResponseAPIRequest) bool {
	if !adaptor.IsXAIResponsesOnlyModel(m) || request == nil {
		return false
	}
	if responseTierContainsFileInput([]any(request.Input)) {
		return true
	}
	for _, tool := range request.Tools {
		if kind, _ := tooling.ClassifyResponseTool(tool.Type); kind == tooling.ResponseToolHosted {
			return true
		}
	}
	return false
}
