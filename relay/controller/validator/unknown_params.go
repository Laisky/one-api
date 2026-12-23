package validator

import (
	"encoding/json"
	"reflect"
	"strings"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// GetKnownParameters returns the top-level JSON parameter names that the accepted
// general and rerank request structs declare.
func GetKnownParameters() map[string]bool {
	known := make(map[string]bool)
	for _, request := range []reflect.Type{
		reflect.TypeFor[model.GeneralOpenAIRequest](),
		reflect.TypeFor[model.RerankRequest](),
	} {
		for field := range request.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name != "" && name != "-" {
				known[name] = true
			}
		}
	}
	return known
}

// LogUnknownParameters warns about top-level request parameters that one-api does
// not know. They are not refused, so a parameter a provider adds keeps working on a
// channel that receives the caller's own body; a converted request drops them.
// Parameters: c carries the logger and the selected channel, whose Jina extensions
// are excluded, and requestBody is the raw JSON body.
func LogUnknownParameters(c *gin.Context, requestBody []byte) {
	if unknown := filterJinaNativeParameters(c, findUnknownParameters(requestBody)); len(unknown) > 0 {
		gmw.GetLogger(c).Warn("request contains parameters that one-api does not know; a channel that takes the original body still receives them",
			zap.Strings("unknown_params", unknown))
	}
}

// findUnknownParameters returns the top-level names of requestBody that no known
// request struct declares, or nil when it is not a JSON object.
func findUnknownParameters(requestBody []byte) []string {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(requestBody, &request); err != nil {
		return nil
	}
	known := GetKnownParameters()
	var unknown []string
	for name := range request {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	return unknown
}
