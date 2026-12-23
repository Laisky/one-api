package anthropic

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// TestConvertedWebSearchToolType pins the platforms that run a search and its version: the
// basic one, whose answers carry citations, unless the caller names a version of Claude's.
func TestConvertedWebSearchToolType(t *testing.T) {
	cases := []struct {
		name    string
		channel int
		model   string
		runs    bool
	}{
		{"anthropic_opus_4_6", channeltype.Anthropic, "claude-opus-4-6", true},
		{"anthropic_haiku_5_5", channeltype.Anthropic, "claude-haiku-5-5", true},
		{"anthropic_mythos_preview", channeltype.Anthropic, "claude-mythos-preview", true},
		{"anthropic_sonnet_4_5", channeltype.Anthropic, "claude-sonnet-4-5-20250929", true},
		{"anthropic_unknown_alias", channeltype.Anthropic, "house-model", true},
		{"azure_claude", channeltype.Azure, "claude-opus-4-6", true},
		{"azure_gpt", channeltype.Azure, "gpt-5", false},
		{"vertex_claude", channeltype.VertextAI, "claude-opus-4-6@20260101", true},
		{"vertex_gemini", channeltype.VertextAI, "gemini-2.5-pro", false},
		{"bedrock", channeltype.AwsClaude, "claude-opus-4-6", false},
		{"claude_compatible", channeltype.ClaudeCompatible, "claude-opus-4-6", false},
		{"openai", channeltype.OpenAI, "claude-opus-4-6", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := &meta.Meta{ChannelType: tc.channel, ActualModelName: tc.model, OriginModelName: tc.model}
			for declared, want := range map[string]string{
				"web_search": WebSearchToolTypeBasic, "web_search_preview": WebSearchToolTypeBasic,
				"web_search_2025_08_26": WebSearchToolTypeBasic, "web_search_options": WebSearchToolTypeBasic, "": WebSearchToolTypeBasic,
				WebSearchToolTypeBasic: WebSearchToolTypeBasic, WebSearchToolTypeDynamic: WebSearchToolTypeDynamic,
				" Web_Search_20260318 ": "web_search_20260318",
			} {
				if !tc.runs {
					want = ""
				}
				require.Equal(t, want, ConvertedWebSearchToolType(info, declared), declared)
			}
		})
	}
	require.Empty(t, ConvertedWebSearchToolType(nil, "web_search"))
}

// TestConvertedWebSearchToolFromResponsesCodex maps the Codex live declaration.
func TestConvertedWebSearchToolFromResponsesCodex(t *testing.T) {
	var tool openai.ResponseAPITool
	require.NoError(t, json.Unmarshal([]byte(`{"type":"web_search","external_web_access":true,"search_context_size":"high",
		"search_content_types":["text","image"],"filters":{"allowed_domains":[" example.com ","","docs.example.com/blog"]},
		"user_location":{"type":"approximate","country":"US","region":"California","city":"San Francisco","timezone":"America/Los_Angeles"}}`), &tool))

	converted, err := ConvertedWebSearchToolFromResponses(tool, WebSearchToolTypeDynamic)
	require.NoError(t, err)
	encoded, err := json.Marshal(converted)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"web_search_20260209","name":"web_search","max_uses":10,"allowed_domains":["example.com","docs.example.com/blog"],
		"user_location":{"type":"approximate","city":"San Francisco","region":"California","country":"US","timezone":"America/Los_Angeles"}}`, string(encoded))

	var bare openai.ResponseAPITool
	require.NoError(t, json.Unmarshal([]byte(`{"type":"web_search","external_web_access":false}`), &bare))
	converted, err = ConvertedWebSearchToolFromResponses(bare, WebSearchToolTypeBasic)
	require.NoError(t, err)
	encoded, err = json.Marshal(converted)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"web_search_20250305","name":"web_search","max_uses":10}`, string(encoded))
}

// TestConvertedWebSearchToolFromResponsesBlocksDomains proves both names of the
// exclusion list reach Claude: blocked_domains, which OpenAI documents, and
// disallowed_domains. A lost list would search domains the caller excluded.
func TestConvertedWebSearchToolFromResponsesBlocksDomains(t *testing.T) {
	for filters, want := range map[string][]string{
		`{"blocked_domains":["a.com"," b.com "]}`:                                      {"a.com", "b.com"},
		`{"disallowed_domains":["a.com"]}`:                                             {"a.com"},
		`{"disallowed_domains":["a.com","b.com"],"blocked_domains":["b.com","c.com"]}`: {"a.com", "b.com", "c.com"},
		`{"disallowed_domains":[],"blocked_domains":[""]}`:                             nil,
	} {
		var tool openai.ResponseAPITool
		require.NoError(t, json.Unmarshal([]byte(`{"type":"web_search","filters":`+filters+`}`), &tool))
		converted, err := ConvertedWebSearchToolFromResponses(tool, WebSearchToolTypeBasic)
		require.NoError(t, err, filters)
		require.Equal(t, want, converted.BlockedDomains, filters)
		require.Empty(t, converted.AllowedDomains, filters)
	}
}

// TestConvertedWebSearchToolFromResponsesRejects bounds untrusted options.
func TestConvertedWebSearchToolFromResponsesRejects(t *testing.T) {
	many := make([]string, maxConvertedWebSearchDomains+1)
	for i := range many {
		many[i] = "example.com"
	}
	manyJSON, err := json.Marshal(many)
	require.NoError(t, err)
	fullJSON, err := json.Marshal(many[1:])
	require.NoError(t, err)
	cases := map[string]string{
		"both_filters":     `{"type":"web_search","filters":{"allowed_domains":["a.com"],"disallowed_domains":["b.com"]}}`,
		"both_documented":  `{"type":"web_search","filters":{"allowed_domains":["a.com"],"blocked_domains":["b.com"]}}`,
		"too_many_blocked": `{"type":"web_search","filters":{"disallowed_domains":["a.com"],"blocked_domains":` + string(fullJSON) + `}}`,
		"too_many":         `{"type":"web_search","filters":{"allowed_domains":` + string(manyJSON) + `}}`,
		"long_domain":      `{"type":"web_search","filters":{"allowed_domains":["` + strings.Repeat("a", maxConvertedWebSearchFieldBytes+1) + `"]}}`,
		"exact_location":   `{"type":"web_search","user_location":{"type":"exact","city":"Paris"}}`,
		"long_location":    `{"type":"web_search","user_location":{"type":"approximate","city":"` + strings.Repeat("c", maxConvertedWebSearchFieldBytes+1) + `"}}`,
		"no_version":       "",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			var tool openai.ResponseAPITool
			version := WebSearchToolTypeBasic
			if raw == "" {
				raw, version = `{"type":"web_search"}`, "web_search_2025_08_26" // OpenAI's, which Claude does not have
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &tool))
			_, err := ConvertedWebSearchToolFromResponses(tool, version)
			require.Error(t, err)
			require.True(t, errors.Is(err, ErrConvertedWebSearchNotRepresentable))
		})
	}
}

// TestConvertRequestAppendsConvertedWebSearch proves the converter appends the
// recorded server tool without input_schema and leaves caller tools unchanged.
func TestConvertRequestAppendsConvertedWebSearch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newContext := func() *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		gmw.SetLogger(c, glog.Shared.Named("anthropic-web-search-test"))
		return c
	}
	request := func(name string) model.GeneralOpenAIRequest {
		return model.GeneralOpenAIRequest{
			Model:    "claude-opus-4-6",
			Messages: []model.Message{{Role: "user", Content: "news?"}},
			Tools: []model.Tool{{Type: "function", Function: &model.Function{
				Name: name, Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
			}}},
		}
	}
	search := &Tool{Type: WebSearchToolTypeDynamic, Name: "web_search", AllowedDomains: []string{"example.com"}}

	c := newContext()
	SetConvertedWebSearchTool(c, search)
	converted, err := ConvertRequest(c, request("lookup"))
	require.NoError(t, err)
	encoded, err := json.Marshal(converted.Tools)
	require.NoError(t, err)
	require.JSONEq(t, `[{"name":"lookup","input_schema":{"type":"object","properties":{}}},
		{"type":"web_search_20260209","name":"web_search","allowed_domains":["example.com"]}]`, string(encoded))

	// The recorded declaration is copied, so converter output cannot alias it.
	converted.Tools[1].AllowedDomains[0] = "mutated.example"
	require.Equal(t, "example.com", search.AllowedDomains[0])

	plain, err := ConvertRequest(newContext(), request("lookup"))
	require.NoError(t, err)
	require.Len(t, plain.Tools, 1)

	clash := newContext()
	SetConvertedWebSearchTool(clash, search)
	skipped, err := ConvertRequest(clash, request("web_search"))
	require.NoError(t, err)
	require.Len(t, skipped.Tools, 1, "a caller tool named web_search keeps the name")
	require.Empty(t, skipped.Tools[0].Type)
}
