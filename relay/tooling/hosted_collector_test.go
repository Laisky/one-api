package tooling

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// itemEvent renders an output item event. Parameters: phase is added or done and
// item is the item's JSON.
func itemEvent(phase, item string) string {
	return fmt.Sprintf(`{"type":"response.output_item.%s","output_index":0,"item":%s}`, phase, item)
}

// responseEvent renders a lifecycle event. Parameters: phase is the event suffix,
// id the response ID, and extra further members starting with a comma.
func responseEvent(phase, id, extra string) string {
	return fmt.Sprintf(`{"type":"response.%s","response":{"id":%q,"object":"response"%s}}`, phase, id, extra)
}

// TestHostedToolCollector checks which work is counted from realistic streams:
// deduplication, provider counts, container identity and size, and image usage.
func TestHostedToolCollector(t *testing.T) {
	t.Parallel()
	const (
		search   = `{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","query":"q"}}`
		openPage = `{"id":"ws_2","type":"web_search_call","status":"completed","action":{"type":"open_page","url":"https://example.com"}}`
		file     = `{"id":"fs_1","type":"file_search_call","status":"completed"}`
		auto1g   = `[{"type":"code_interpreter","container":{"type":"auto"}},{"type":"shell","environment":{"type":"container_auto"}}]`
	)
	code := func(id, container string) string {
		return fmt.Sprintf(`{"id":%q,"type":"code_interpreter_call","status":"completed","container_id":%q}`, id, container)
	}
	shell := func(id, environment string) string {
		return fmt.Sprintf(`{"id":%q,"type":"shell_call","status":"completed","environment":%s}`, id, environment)
	}
	for name, tc := range map[string]struct {
		tools  string
		events []string
		want   HostedToolReceipt
	}{
		"item events and final output count once": {`[{"type":"web_search"},{"type":"file_search"}]`, []string{
			responseEvent("created", "r", ""), itemEvent("added", `{"id":"ws_1","type":"web_search_call","status":"in_progress"}`), itemEvent("done", search), itemEvent("done", search), itemEvent("done", file),
			responseEvent("completed", "r", `,"output":[`+search+`,`+file+`]`), responseEvent("completed", "r", `,"output":[`+search+`,`+file+`]`), itemEvent("done", search),
		}, HostedToolReceipt{Calls: map[string]int64{"web_search": 1, "file_search": 1}}},
		"only searches count": {`[{"type":"web_search"}]`, []string{
			itemEvent("added", `{"id":"ws_2","type":"web_search_call","status":"in_progress"}`), itemEvent("done", openPage),
			responseEvent("completed", "r", `,"output":[`+openPage+`,`+search+`,{"id":"ws_3","type":"web_search_call"}]`),
		}, HostedToolReceipt{Calls: map[string]int64{"web_search": 2}}},
		"provider count replaces items": {`[{"type":"web_search_preview"}]`, []string{
			responseEvent("completed", "r", `,"output":[`+search+`,`+openPage+`],"tool_usage":{"web_search":{"num_requests":3}}`),
		}, HostedToolReceipt{Calls: map[string]int64{"web_search_preview": 3}, SearchesReported: true}},
		"provider reports no billable search": {`[{"type":"web_search"}]`, []string{
			responseEvent("completed", "r", `,"output":[`+search+`],"tool_usage":{"web_search":{"num_requests":0}}`),
		}, HostedToolReceipt{SearchesReported: true}},
		"calls in one container are one session": {auto1g, []string{
			responseEvent("completed", "r", `,"output":[`+code("ci_1", "cntr_a1")+`,`+code("ci_2", "cntr_a1")+`,`+shell("sh_1", `{"type":"container_reference","container_id":"cntr_a1"}`)+`]`),
		}, HostedToolReceipt{Calls: map[string]int64{"code_interpreter": 2, "shell": 1}, Sessions: map[string]int64{"code_interpreter": 1},
			Estimates: map[string]string{"code_interpreter": EstimateContainerSession}}},
		"every container is a session": {auto1g, []string{
			responseEvent("completed", "r", `,"output":[`+code("ci_1", "cntr_b1")+`,`+code("ci_2", "cntr_b2")+`,`+shell("sh_1", `null`)+`,`+shell("sh_2", `null`)+`]`),
		}, HostedToolReceipt{Calls: map[string]int64{"code_interpreter": 2, "shell": 2}, Sessions: map[string]int64{"code_interpreter": 2, "shell": 1},
			Estimates: map[string]string{"code_interpreter": EstimateContainerSession, "shell": EstimateContainerSession}}},
		"the response repeats its own tools": {auto1g, []string{
			responseEvent("completed", "r", `,"tools":[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"16g"}}],"output":[`+code("ci_1", "cntr_c1")+`]`),
		}, HostedToolReceipt{Calls: map[string]int64{"code_interpreter": 1}, Sessions: map[string]int64{"code_interpreter_16g": 1},
			Estimates: map[string]string{"code_interpreter_16g": EstimateContainerSession}}},
		"a long response is several sessions": {auto1g, []string{
			responseEvent("completed", "r", `,"created_at":1000,"completed_at":3401,"output":[`+code("ci_1", "cntr_d1")+`]`),
		}, HostedToolReceipt{Calls: map[string]int64{"code_interpreter": 1}, Sessions: map[string]int64{"code_interpreter": 3},
			Estimates: map[string]string{"code_interpreter": EstimateContainerSession}}},
		"an existing container of unknown size": {`[{"type":"code_interpreter","container":"cntr_e1"}]`, []string{
			responseEvent("completed", "r", `,"output":[`+code("ci_1", "cntr_e1")+`]`),
		}, HostedToolReceipt{Calls: map[string]int64{"code_interpreter": 1}, Sessions: map[string]int64{"code_interpreter_64g": 1},
			Estimates: map[string]string{"code_interpreter_64g": EstimateContainerSize}}},
		"undeclared container": {``, []string{responseEvent("completed", "r", `,"output":[`+shell("sh_1", `null`)+`]`)},
			HostedToolReceipt{Calls: map[string]int64{"shell": 1}, Sessions: map[string]int64{"shell_64g": 1}, Estimates: map[string]string{"shell_64g": EstimateContainerSize}}},
		"local shell is free": {`[{"type":"shell","environment":{"type":"local"}}]`, []string{
			responseEvent("completed", "r", `,"output":[`+shell("sh_1", `null`)+`,`+shell("sh_2", `{"type":"local"}`)+`]`),
		}, HostedToolReceipt{}},
		"interrupted response keeps started work": {auto1g, []string{
			responseEvent("created", "r", ""), itemEvent("added", code("ci_1", "cntr_f1")), itemEvent("done", file),
		}, HostedToolReceipt{Calls: map[string]int64{"code_interpreter": 1, "file_search": 1}, Sessions: map[string]int64{"code_interpreter": 1},
			Estimates: map[string]string{"code_interpreter": EstimateContainerSession}}},
		"several responses add up": {`[{"type":"web_search"}]`, []string{
			responseEvent("completed", "r1", `,"output":[`+search+`]`), responseEvent("created", "r2", ""), itemEvent("done", `{"id":"ws_9","type":"web_search_call"}`),
			responseEvent("incomplete", "r2", `,"output":[]`), responseEvent("failed", "r3", `,"output":[`+file+`]`),
		}, HostedToolReceipt{Calls: map[string]int64{"web_search": 2, "file_search": 1}}},
		"interleaved responses": {`[{"type":"file_search"}]`, []string{
			responseEvent("created", "r1", ""), responseEvent("created", "r2", ""), itemEvent("done", file),
			responseEvent("completed", "r1", `,"output":[`+file+`]`), responseEvent("completed", "r2", `,"output":[]`),
		}, HostedToolReceipt{Calls: map[string]int64{"file_search": 1}}},
		"items without an ID": {`[{"type":"file_search"}]`, []string{
			itemEvent("done", `{"type":"file_search_call"}`), itemEvent("done", `{"type":"file_search_call"}`),
			responseEvent("completed", "", `,"output":[{"type":"file_search_call"},{"type":"file_search_call"}]`),
		}, HostedToolReceipt{Calls: map[string]int64{"file_search": 2}}},
		"image tokens": {`[{"type":"image_generation","model":"gpt-image-2"}]`, []string{
			responseEvent("completed", "r", `,"output":[{"id":"ig_1","type":"image_generation_call","status":"completed"}],"tool_usage":{"image_gen":{"input_tokens":30,"input_tokens_details":{"image_tokens":20,"text_tokens":10},"cached_tokens":6,"cached_tokens_details":{"cached_image_tokens":5,"cached_text_tokens":1},"output_tokens":700,"total_tokens":730}}`),
		}, HostedToolReceipt{Images: []HostedImageUse{{Model: "gpt-image-2", Images: 1, Tokens: &HostedImageTokens{Input: 30, InputText: 10, InputImage: 20, Cached: 6, CachedText: 1, CachedImage: 5, Output: 700}}}}},
		"image without tokens is estimated": {`[{"type":"image_generation","quality":"low"}]`, []string{
			responseEvent("completed", "r", `,"output":[{"id":"ig_1","type":"image_generation_call","status":"completed","size":"1024x1024"},{"id":"ig_2","type":"image_generation_call","status":"failed"}]`),
		}, HostedToolReceipt{Images: []HostedImageUse{{Images: 1, Size: "1024x1024", Quality: "low"}, {Images: 1, Quality: "low"}}, Estimates: map[string]string{"image_generation": EstimateImageTokens}}},
		"failed image with a zero receipt": {`[{"type":"image_generation"}]`, []string{
			responseEvent("completed", "r", `,"output":[{"id":"ig_1","type":"image_generation_call","status":"failed"}],"tool_usage":{"image_gen":{"input_tokens":0,"output_tokens":0}}`),
		}, HostedToolReceipt{}},
		"unrelated events": {`[]`, []string{`{"type":"response.output_text.delta","delta":"web_search_call"}`, `not json`, `{"type":"error"}`, responseEvent("completed", "r", `,"output":[{"id":"m","type":"message"}]`)}, HostedToolReceipt{}},
	} {
		t.Run(name, func(t *testing.T) {
			collector := NewHostedToolCollector(json.RawMessage(tc.tools))
			for _, event := range tc.events {
				collector.ObserveEvent([]byte(event))
			}
			receipt, observed := collector.Receipt()
			require.True(t, observed)
			require.Equal(t, tc.want, receipt)
			again, _ := collector.Receipt()
			require.Equal(t, receipt, again, "reading the receipt does not consume it")
		})
	}
}

// TestHostedToolCollectorRemembersContainerSize checks that a later request which
// names a container by ID is charged its real size, and that an automatic request
// that reuses a larger container is not charged as a small one.
func TestHostedToolCollectorRemembersContainerSize(t *testing.T) {
	t.Parallel()
	sessions := func(tools, container string) map[string]int64 {
		collector := NewHostedToolCollector(json.RawMessage(tools))
		collector.ObserveResponse([]byte(`{"object":"response","output":[{"id":"ci","type":"code_interpreter_call","container_id":"` + container + `"}]}`))
		receipt, _ := collector.Receipt()
		return receipt.Sessions
	}
	require.Equal(t, map[string]int64{"code_interpreter_4g": 1}, sessions(`[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"4g"}}]`, "cntr_memory"))
	require.Equal(t, map[string]int64{"code_interpreter_4g": 1}, sessions(`[{"type":"code_interpreter","container":"cntr_memory"}]`, "cntr_memory"))
	require.Equal(t, map[string]int64{"code_interpreter_4g": 1}, sessions(`[{"type":"code_interpreter","container":{"type":"auto"}}]`, "cntr_memory"))
	require.Equal(t, map[string]int64{"code_interpreter_64g": 1}, sessions(`[{"type":"code_interpreter","container":"cntr_other"}]`, "cntr_other"))
}

// oneByteReader returns its content one byte at a time to exercise record state
// across reads.
type oneByteReader struct{ io.Reader }

// Read returns at most one byte.
func (r oneByteReader) Read(p []byte) (int, error) { return r.Reader.Read(p[:1]) }

// TestObserveHostedTools settles buffered and streamed bodies through the shared
// charge, checks that the bytes stay unchanged, and that long strings, escapes and
// other APIs do not disturb the receipt.
func TestObserveHostedTools(t *testing.T) {
	gin.SetMode(gin.TestMode)
	image := strings.Repeat("QUJD", 1<<18)
	escaped := strings.Repeat(`\u00e9\"\\`, 2000)
	response := `{"id":"r","object":"response","metadata":{"note":"` + escaped + `"},"output":[{"id":"ig","type":"image_generation_call","result":"` + image + `"},{"id":"fs","type":"file_search_call"},{"id":"ci","type":"code_interpreter_call","container_id":"cntr_observer"}],"tool_usage":{"image_gen":{"input_tokens":0,"output_tokens":1000},"web_search":{"num_requests":2}}}`
	sse := "event: response.output_item.done\r\ndata: " + itemEvent("done", `{"id":"fs","type":"file_search_call"}`) + "\r\n\r\n: comment \"\n\ndata: {\"type\":\"response.completed\",\"response\":" + response + "}"
	const want = int64(2*5_000 + 1_250 + 240_000 + 15_000)
	run := func(body string, mode int, converted any) (*relaymodel.Usage, *model.ToolUsageSummary) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Set(ctxkey.KeyRequestBody, []byte(`{"tools":[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"16g"}}]}`))
		if converted != nil {
			c.Set(ctxkey.ConvertedRequest, converted)
		}
		c.Set(ctxkey.WebSearchCallCount, 9)
		meta := &metalib.Meta{Mode: mode, ChannelType: channeltype.OpenAI, ActualModelName: "gpt-6-sol"}
		resp := &http.Response{Body: io.NopCloser(oneByteReader{strings.NewReader(body)})}
		ObserveHostedTools(c, meta, resp)
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.True(t, bytes.Equal([]byte(body), got), "the body must pass through unchanged")
		usage := &relaymodel.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}
		ApplyBuiltinToolCharges(c, &usage, meta, nil, &openai.Adaptor{})
		before := usage.ToolsCost
		c.Set(ctxkey.WebSearchCallCount, 0)
		ApplyBuiltinToolCharges(c, &usage, meta, nil, &openai.Adaptor{})
		require.Equal(t, before, usage.ToolsCost, "a receipt settles once")
		raw, _ := c.Get(ctxkey.ToolInvocationSummary)
		summary, _ := raw.(*model.ToolUsageSummary)
		return usage, summary
	}

	for name, body := range map[string]string{"json": response, "sse": sse, "envelope": ` {"error":{},"response":` + response + `}`} {
		usage, summary := run(body, relaymode.ResponseAPI, nil)
		// 1000 image output tokens at $30 per million are 15,000 quota units.
		require.Equal(t, want, usage.ToolsCost, name)
		require.Equal(t, map[string]int{"web_search": 2, "file_search": 1, "code_interpreter_16g": 1, "image_generation": 1}, summary.Counts)
		require.Equal(t, map[string]int64{"web_search": 10_000, "file_search": 1_250, "code_interpreter_16g": 240_000, "image_generation": 15_000}, summary.CostByTool)
		require.Contains(t, summary.Entries, model.ToolUsageEntry{Tool: "code_interpreter_16g", Source: "estimate:container_full_session", Count: 1, Cost: 240_000})
	}

	unseen := strings.Replace(response, "cntr_observer", "cntr_observer_unseen", 1)
	usage, _ := run(unseen, relaymode.ChatCompletions, &openai.ResponseAPIRequest{})
	require.Equal(t, want+960_000-240_000, usage.ToolsCost, "a converted request declares no container, so its size is unknown")
	usage, _ = run(response, relaymode.ChatCompletions, nil)
	require.EqualValues(t, 45_000, usage.ToolsCost, "other upstream APIs keep the handler counters")
}
