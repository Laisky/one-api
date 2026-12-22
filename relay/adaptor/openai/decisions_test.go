package openai

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
)

const decisionsTestModel = "gpt-6-luna"

// decisionsTestBody returns a Decisions body with the given input and question
// instructions, both raw JSON.
func decisionsTestBody(input, instructions string) []byte {
	return fmt.Appendf(nil, `{"model":%q,"input":%s,"questions":[{"type":"predicate","instructions":%s}]}`,
		decisionsTestModel, input, instructions)
}

// estimateDecisions parses body and returns its admission estimate.
func estimateDecisions(t *testing.T, body []byte) int {
	t.Helper()
	request, err := ParseDecisionsRequest(body)
	require.NoError(t, err)
	tokens, err := request.EstimateInputTokens(t.Context(), decisionsTestModel)
	require.NoError(t, err)
	return tokens
}

// TestSupportsDecisions verifies that only the documented model on a native OpenAI
// channel is served. Parameters: t is the test handle.
func TestSupportsDecisions(t *testing.T) {
	t.Parallel()
	require.True(t, SupportsDecisions(channeltype.OpenAI, decisionsTestModel))
	for _, name := range []string{"", "gpt-6-sol", "gpt-6-luna-mini", "GPT-6-Luna"} {
		require.False(t, SupportsDecisions(channeltype.OpenAI, name), "model %q", name)
	}
	for _, channelType := range []int{channeltype.Azure, channeltype.OpenAICompatible, channeltype.OpenRouter} {
		require.False(t, SupportsDecisions(channelType, decisionsTestModel), "channel type %d", channelType)
	}
}

// TestParseDecisionsRequestCacheWrites verifies which cache controls permit a
// billed cache write. Parameters: t is the test handle.
func TestParseDecisionsRequestCacheWrites(t *testing.T) {
	t.Parallel()
	breakpoint := `[{"role":"user","content":[{"type":"input_text","text":"x","prompt_cache_breakpoint":{"mode":"explicit"}}]}]`
	for name, tc := range map[string]struct {
		input, options string
		writes         bool
	}{
		"default":                     {`"x"`, "", true},
		"null options":                {`"x"`, `null`, true},
		"implicit":                    {`"x"`, `{"mode":"implicit","ttl":"30m"}`, true},
		"explicit without breakpoint": {`"x"`, `{"mode":"explicit"}`, false},
		"explicit with breakpoint":    {breakpoint, `{"mode":"explicit"}`, true},
	} {
		body := decisionsTestBody(tc.input, `"y"`)
		if tc.options != "" {
			body = []byte(strings.TrimSuffix(string(body), "}") + `,"prompt_cache_options":` + tc.options + `}`)
		}
		request, err := ParseDecisionsRequest(body)
		require.NoError(t, err, name)
		require.Equal(t, tc.writes, request.CacheWrites, name)
	}
}

// TestDecisionsEstimateCountsImages verifies that every image is reserved,
// wherever it appears: a remote image at the documented maximum, an inline image
// by its own size, and an image named inside caller JSON as plain text.
// Parameters: t is the test handle.
func TestDecisionsEstimateCountsImages(t *testing.T) {
	t.Parallel()
	const pixel = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	const remote = "https://example.com/a.png"
	part := func(url, extra string) string {
		return fmt.Sprintf(`[{"type":"input_image","image_url":%q%s}]`, url, extra)
	}
	message := func(content string) string { return `[{"role":"user","content":` + content + `}]` }
	const maxImage = 36_000 // 30,000 patches x 1.2.
	text := estimateDecisions(t, decisionsTestBody(message(`[]`), `"y"`))
	require.Less(t, text, 200)

	for name, body := range map[string][]byte{
		"shared input":         decisionsTestBody(message(part(remote, "")), `"y"`),
		"original detail":      decisionsTestBody(message(part(remote, `,"detail":"original"`)), `"y"`),
		"question image":       decisionsTestBody(message(`[]`), part(remote, "")),
		"type left to default": decisionsTestBody(message(`[{"image_url":"`+remote+`"}]`), `"y"`),
	} {
		require.InDelta(t, text+maxImage, estimateDecisions(t, body), 60, name)
	}
	require.InDelta(t, text+2*maxImage, estimateDecisions(t, decisionsTestBody(message(part(remote, "")), part(remote, ""))), 90, "both")
	require.Less(t, estimateDecisions(t, decisionsTestBody(message(part(pixel, "")), `"y"`)), text+100, "an inline image is measured")
	data := `[{"type":"input_json","data":{"image_url":"` + remote + `"}}]`
	require.Less(t, estimateDecisions(t, decisionsTestBody(message(data), `"y"`)), text+100, "caller JSON fetches no image")
}

// TestDecisionsEstimateCountsEveryQuestion verifies that text and each question
// raise the estimate. Parameters: t is the test handle.
func TestDecisionsEstimateCountsEveryQuestion(t *testing.T) {
	t.Parallel()
	short := estimateDecisions(t, decisionsTestBody(`"x"`, `"y"`))
	long := estimateDecisions(t, decisionsTestBody(`"`+strings.Repeat("evidence ", 1_000)+`"`, `"y"`))
	require.GreaterOrEqual(t, long-short, 999)
	question := `{"type":"predicate","instructions":"y"}`
	many := `{"model":"gpt-6-luna","input":"x","questions":[` + strings.TrimSuffix(strings.Repeat(question+",", 400), ",") + `]}`
	require.GreaterOrEqual(t, estimateDecisions(t, []byte(many))-short, 399*decisionsTokensPerQuestion)
}

// TestDecisionsBodyKeepsClientBytes verifies that an unmodified body is forwarded
// byte for byte and that a rewrite touches only the model. Parameters: t is the
// test handle.
func TestDecisionsBodyKeepsClientBytes(t *testing.T) {
	t.Parallel()
	raw := []byte("{\n \"questions\":[{\"type\":\"predicate\",\"instructions\":\"a < b && c\"}], \"input\":\"<x>\\u00e9\", \"model\":\"alias\"}")
	request, err := ParseDecisionsRequest(raw)
	require.NoError(t, err)
	body, err := request.Body(raw, false)
	require.NoError(t, err)
	require.Equal(t, string(raw), string(body))

	require.NoError(t, request.SetModel(decisionsTestModel))
	body, err = request.Body(raw, true)
	require.NoError(t, err)
	require.JSONEq(t, strings.Replace(string(raw), "alias", decisionsTestModel, 1), string(body))
	require.Contains(t, string(body), "a < b && c")
}

// TestParseDecisionsUsage verifies which receipts state the charge exactly.
// Parameters: t is the test handle.
func TestParseDecisionsUsage(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"absent": ``, "null": `null`, "empty": `{}`, "zero input": `{"input_tokens":0,"output_tokens":5}`,
		"negative input": `{"input_tokens":-4}`, "wrong type": `{"input_tokens":"12"}`, "not an object": `[1]`,
	} {
		usage := parseDecisionsUsage(json.RawMessage(raw))
		require.Equal(t, DecisionsUsageMissing, usage.BillingEstimateReason, name)
	}
	usage := parseDecisionsUsage(json.RawMessage(
		`{"input_tokens":100,"input_tokens_details":{"cached_tokens":60,"cache_write_tokens":40},"output_tokens":7,"total_tokens":107}`))
	require.Empty(t, usage.BillingEstimateReason)
	require.Equal(t, []int{100, 60, 40, 7},
		[]int{usage.PromptTokens, usage.PromptTokensDetails.CachedTokens, usage.CacheWrite5mTokens, usage.CompletionTokens})
	require.Equal(t, model.PromptCacheIncluded, usage.PromptCache)
	for name, raw := range map[string]string{
		"unreadable write":    `{"input_tokens":100,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":"many"}}`,
		"negative cached":     `{"input_tokens":100,"input_tokens_details":{"cached_tokens":-5,"cache_write_tokens":0}}`,
		"sum above input":     `{"input_tokens":100,"input_tokens_details":{"cached_tokens":60,"cache_write_tokens":41}}`,
		"sum overflows int64": `{"input_tokens":100,"input_tokens_details":{"cached_tokens":9223372036854775807,"cache_write_tokens":9223372036854775807}}`,
	} {
		require.Equal(t, DecisionsUsageInconsistent, parseDecisionsUsage(json.RawMessage(raw)).BillingEstimateReason, name)
	}
}
