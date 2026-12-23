package ali

import (
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// Search is the web search a Chat request asks Alibaba's native API to run.
type Search struct {
	// On turns the search on.
	On bool
	// Options are the caller's search_options, empty when absent, and Strategy is the
	// search_strategy among them, which sets the price.
	Options  json.RawMessage
	Strategy string
}

// RequestedSearch reads how a request asks for a search: by the model suffix
// -internet, by the web_search_options of Chat Completions, or by the provider's own
// enable_search with search_options, as root fields or in extra_body. The conversion
// and the tool prices both use it, so that a search runs exactly when it is charged.
// Parameters: c holds the caller's body, modelName is the provider model and request the
// canonical request. Returns: the search, which is off by default.
func RequestedSearch(c *gin.Context, modelName string, request *model.GeneralOpenAIRequest) Search {
	fields := map[string]json.RawMessage{}
	if c != nil && c.Request != nil && c.Request.URL != nil && relaymode.GetByPath(c.Request.URL.Path) == relaymode.ChatCompletions {
		raw, _ := c.Get(ctxkey.KeyRequestBody)
		body, _ := raw.([]byte)
		if err := json.Unmarshal(body, &fields); err != nil {
			fields = map[string]json.RawMessage{} // a form has no such field
		}
	}
	for _, name := range []string{"enable_search", "search_options"} {
		if value := request.ExtraBody[name]; value != nil && fields[name] == nil {
			if encoded, err := json.Marshal(value); err == nil {
				fields[name] = encoded
			}
		}
	}
	var enable bool
	search := Search{On: json.Unmarshal(fields["enable_search"], &enable) == nil && enable}
	search.On = search.On || request.WebSearchOptions != nil || strings.HasSuffix(modelName, EnableSearchModelSuffix)
	if !search.On {
		return Search{}
	}
	search.Options = fields["search_options"]
	var options struct {
		Strategy string `json:"search_strategy"`
	}
	if json.Unmarshal(search.Options, &options) == nil { // the provider refuses other values
		search.Strategy = options.Strategy
	}
	return search
}
