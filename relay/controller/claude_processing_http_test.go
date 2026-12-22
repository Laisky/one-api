package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// claudeWireBalance is the finite balance each run starts from, large enough that
// no reservation is refused.
const claudeWireBalance = int64(5_000_000)

// claudeWirePlatform is one hosting platform of Claude models.
type claudeWirePlatform struct {
	name    string
	channel int
	config  model.ChannelConfig
}

var (
	claudeWireFirstParty = claudeWirePlatform{name: "anthropic", channel: channeltype.Anthropic}
	claudeWireFoundry    = claudeWirePlatform{name: "foundry", channel: channeltype.Azure}
	claudeWireBedrock    = claudeWirePlatform{name: "bedrock", channel: channeltype.AwsClaude,
		config: model.ChannelConfig{Region: "us-east-1", AK: "wire-access", SK: "wire-secret"}}
	claudeWireVertexGlobal = claudeWirePlatform{name: "vertex_global", channel: channeltype.VertextAI,
		config: model.ChannelConfig{VertexAIProjectID: "wire-project", Region: "global"}}
	claudeWireVertexUS = claudeWirePlatform{name: "vertex_us", channel: channeltype.VertextAI,
		config: model.ChannelConfig{VertexAIProjectID: "wire-project", Region: "us"}}
)

// claudeWireFormat is one client API format with its endpoint and request shape.
type claudeWireFormat struct {
	name, path, body string
	relay            func(*gin.Context) *relaymodel.ErrorWithStatusCode
}

// claudeWireFormats lists the three client formats. Their prompts are equal, and
// each body ends before its closing brace so a case can append members.
var claudeWireFormats = []claudeWireFormat{
	{"messages", "/v1/messages", `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"hello"}]`, RelayClaudeMessagesHelper},
	{"chat", "/v1/chat/completions", `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"hello"}]`, RelayTextHelper},
	{"responses", "/v1/responses", `{"model":"alias","max_output_tokens":2000,"input":"hello"`, RelayResponseAPIHelper},
}

// claudeWireCase is one relayed request with the provider's scripted reply.
type claudeWireCase struct {
	platform claudeWirePlatform
	format   claudeWireFormat
	// model is the provider model, members the JSON members appended to the client
	// request, and tooling an optional channel tool configuration.
	model, members string
	stream         bool
	// startUsage and usage are the opening and final usage objects; startUsage is
	// used in streams only and defaults to usage.
	startUsage, usage string
	// serverTool optionally names a server tool the reply calls before its text.
	serverTool string
	// replies optionally scripts one complete provider message per call, instead
	// of usage. The last one answers every further call, and claudeWireDropped
	// closes the connection without an answer.
	replies []string
	prepare func(*gin.Context, *model.Channel)
}

// claudeWireDropped is a scripted reply that never arrives, claudeWireRefused starts the
// body of one with status 400, and claudeWireFailed of one with status 500.
const (
	claudeWireDropped = "dropped"
	claudeWireRefused = "refused:"
	claudeWireFailed  = "failed:"
)

// claudeWireRound is one provider request and the quota held when it arrived.
type claudeWireRound struct {
	path    string
	headers http.Header
	body    []byte
	held    int64
}

// claudeWireResult is the observable outcome of one run.
type claudeWireResult struct {
	c      *gin.Context
	apiErr *relaymodel.ErrorWithStatusCode
	calls  int32
	// claudeWireRound is the first provider request, rounds all of them in order,
	// and charged the final charge of the user and the token.
	claudeWireRound
	rounds  []claudeWireRound
	charged int64
	client  string
}

// claudeWireMessage returns the provider reply: a JSON message, or an SSE
// transcript for a stream.
func claudeWireMessage(tc claudeWireCase) string {
	call := ""
	if tc.serverTool != "" {
		call = fmt.Sprintf(`{"type":"server_tool_use","id":"srvtoolu_wire","name":%q,"input":{}}`, tc.serverTool)
	}
	if !tc.stream {
		content := `{"type":"text","text":"ok"}`
		if call != "" {
			content = call + "," + content
		}
		return fmt.Sprintf(`{"id":"msg_wire","type":"message","role":"assistant","model":%q,"content":[%s],"stop_reason":"end_turn","stop_sequence":null,"usage":%s}`, tc.model, content, tc.usage)
	}
	start := tc.startUsage
	if start == "" {
		start = tc.usage
	}
	events := [][2]string{
		{"message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_wire","type":"message","role":"assistant","model":%q,"content":[],"stop_reason":null,"stop_sequence":null,"usage":%s}}`, tc.model, start)},
	}
	text := 0
	if call != "" {
		text = 1
		events = append(events, [2]string{"content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":%s}`, call)},
			[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`})
	}
	events = append(events, [][2]string{
		{"content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, text)},
		{"content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"ok"}}`, text)},
		{"content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, text)},
		{"message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":%s}`, tc.usage)},
		{"message_stop", `{"type":"message_stop"}`},
	}...)
	var out strings.Builder
	for _, event := range events {
		fmt.Fprintf(&out, "event: %s\ndata: %s\n\n", event[0], event[1])
	}
	return out.String()
}

// runClaudeWire relays one client request through the real controller, adaptor
// and billing to a loopback provider. Parameters: t owns the fixtures and tc
// describes the run. Returns: its outcome after post-response billing finished.
func runClaudeWire(t *testing.T, tc claudeWireCase) claudeWireResult {
	t.Helper()
	xaiVideoSetup(t, claudeWireBalance, false)
	reply := providerMatrixReply{contentType: "application/json", body: []byte(claudeWireMessage(tc))}
	bedrock := tc.platform.channel == channeltype.AwsClaude
	if tc.stream {
		reply.contentType = "text/event-stream"
		if bedrock {
			reply = providerMatrixBedrockFrames(t, reply.body)
		}
	}
	type observation struct {
		round claudeWireRound
		err   error
	}
	observed := make(chan observation, 16)
	var calls atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := int(calls.Add(1))
		var got observation
		got.round.path, got.round.headers = r.URL.Path, r.Header.Clone()
		got.round.body, got.err = io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		var user model.User
		if got.err == nil {
			got.err = model.DB.First(&user, fallbackUserID).Error
		}
		got.round.held = claudeWireBalance - user.Quota
		select {
		case observed <- got:
		default:
		}
		w.Header().Set("Content-Type", reply.contentType)
		if bedrock {
			w.Header().Set("X-Amzn-Bedrock-Content-Type", "application/json")
		}
		if len(tc.replies) > 0 {
			scripted := tc.replies[min(call, len(tc.replies))-1]
			if scripted == claudeWireDropped {
				panic(http.ErrAbortHandler)
			}
			if refusal, refused := strings.CutPrefix(scripted, claudeWireRefused); refused {
				w.WriteHeader(http.StatusBadRequest)
				scripted = refusal
			} else if failure, failed := strings.CutPrefix(scripted, claudeWireFailed); failed {
				w.WriteHeader(http.StatusInternalServerError)
				scripted = failure
			}
			_, _ = io.WriteString(w, scripted)
			return
		}
		_, _ = w.Write(reply.body)
	})
	var base string
	if bedrock {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		dir := t.TempDir()
		t.Setenv("AWS_ENDPOINT_URL", server.URL)
		t.Setenv("AWS_MAX_ATTEMPTS", "1")
		t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
		base = server.URL
	} else {
		server := httptest.NewTLSServer(handler)
		t.Cleanup(server.Close)
		previous := client.HTTPClient
		client.HTTPClient = server.Client()
		t.Cleanup(func() { client.HTTPClient = previous })
		base = server.URL
	}
	key := fmt.Sprintf("vertexai-token-%d", fallbackChannelID)
	vertexai.Cache.Set(key, "wire-token", time.Minute)
	t.Cleanup(func() { vertexai.Cache.Delete(key) })

	body := fmt.Sprintf(`%s,"stream":%t%s}`, tc.format.body, tc.stream, tc.members)
	c, recorder, requestID := protocolContext(t, tc.platform.channel, tc.model, tc.format.path, body, base, claudeWireBalance, 1, false, nil)
	c.Set(ctxkey.Config, tc.platform.config)
	if tc.prepare != nil {
		channel, ok := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
		require.True(t, ok)
		tc.prepare(c, channel)
	}
	responseNamespaceCleanLedger(t, requestID)
	apiErr := tc.format.relay(c)
	drainCriticalTasks(t)
	result := claudeWireResult{}
	for len(observed) > 0 {
		got := <-observed
		require.NoError(t, got.err)
		result.rounds = append(result.rounds, got.round)
	}
	if len(result.rounds) > 0 {
		result.claudeWireRound = result.rounds[0]
	}
	result.c, result.apiErr, result.calls, result.client = c, apiErr, calls.Load(), recorder.Body.String()
	result.charged = claudeWireBalance - reloadUserQuota(t)
	require.Equal(t, claudeWireBalance-result.charged, tokenRemainQuotaForAudit(t, fallbackTokenID), "the token pays what the user pays")
	if apiErr == nil {
		require.Equal(t, result.charged, requestCostQuota(t, requestID), "the request ledger agrees with the balance")
		require.Equal(t, result.charged, consumeLogQuota(t, requestID), "the consume log agrees with the balance")
	}
	return result
}

// claudeWireUsage returns a provider usage object with 1,000 uncached input,
// 1,000 five-minute and 1,000 one-hour cache writes, 10,000 cached input and
// 1,000 output tokens, plus extra members.
func claudeWireUsage(extra string) string {
	return `{"input_tokens":1000,"cache_creation_input_tokens":2000,"cache_read_input_tokens":10000,"cache_creation":{"ephemeral_5m_input_tokens":1000,"ephemeral_1h_input_tokens":1000},"output_tokens":1000` + extra + `}`
}

// claudeWireOpus55Quota is the price of claudeWireUsage on Claude Opus 5.5 at
// standard speed without a surcharge: 1,000 x (4 + 5 + 8 + 20) + 10,000 x 0.20 USD
// per million tokens is USD 0.039, and one USD is 500,000 quota.
const claudeWireOpus55Quota = 19_500

// TestClaudeReceiptProcessingIsChargedOnEveryFormat relays each client format to
// the first-party API and settles the speed and location the provider reports.
// The workspace-default case sends no processing control at all.
func TestClaudeReceiptProcessingIsChargedOnEveryFormat(t *testing.T) {
	for _, format := range claudeWireFormats {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, members, extra string
				want                 int64
			}{
				{"standard", "", `,"speed":"standard","inference_geo":"global"`, claudeWireOpus55Quota},
				{"workspace_default_us", "", `,"inference_geo":"us"`, claudeWireOpus55Quota * 11 / 10},
				{"requested_us", `,"inference_geo":"us"`, `,"inference_geo":"us"`, claudeWireOpus55Quota * 11 / 10},
				{"fast", `,"speed":"fast"`, `,"speed":"fast"`, claudeWireOpus55Quota * 2},
				{"fast_us", `,"speed":"fast","inference_geo":"us"`, `,"speed":"fast","inference_geo":"us"`, claudeWireOpus55Quota * 22 / 10},
				{"fast_requested_standard_served", `,"speed":"fast"`, `,"speed":"standard"`, claudeWireOpus55Quota},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", format.name, stream, tc.name), func(t *testing.T) {
					result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, stream: stream,
						model: "claude-opus-5-5", members: tc.members, usage: claudeWireUsage(tc.extra)})
					require.Nil(t, result.apiErr, "%v", result.apiErr)
					require.EqualValues(t, 1, result.calls)
					require.Equal(t, "/v1/messages", result.path)
					// Compute may round a binary fraction up by one quota.
					require.InDelta(t, tc.want, result.charged, 1)
					require.GreaterOrEqual(t, result.charged, tc.want)
					var sent map[string]any
					require.NoError(t, json.Unmarshal(result.body, &sent))
					wantSpeed, wantGeo := any(nil), any(nil)
					if strings.Contains(tc.members, `"speed"`) {
						wantSpeed = "fast"
					}
					if strings.Contains(tc.members, `"inference_geo"`) {
						wantGeo = "us"
					}
					require.Equal(t, wantSpeed, sent["speed"])
					require.Equal(t, wantGeo, sent["inference_geo"])
					if format.name == "messages" {
						for _, member := range strings.Split(strings.TrimPrefix(tc.extra, ","), ",") {
							require.Contains(t, result.client, member, "the native client keeps the provider's receipt")
						}
					}
				})
			}
		}
	}
}

// TestClaudeRequestedProcessingIsReservedBeforeDispatch proves the hold taken
// before the provider call covers the processing the request asks for, on every
// client format and in every place the control can be sent.
func TestClaudeRequestedProcessingIsReservedBeforeDispatch(t *testing.T) {
	for _, format := range claudeWireFormats {
		spellings := []string{`,"speed":"fast","inference_geo":"us"`}
		if format.name == "chat" {
			spellings = append(spellings, `,"extra_body":{"speed":"fast","inference_geo":"us"}`)
		}
		run := func(members string) int64 {
			result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format,
				model: "claude-opus-5-5", members: members, usage: claudeWireUsage("")})
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			require.Positive(t, result.held)
			return result.held
		}
		t.Run(format.name, func(t *testing.T) {
			standard := run("")
			// 2,000 output tokens at USD 20 per million are 20,000 quota.
			require.GreaterOrEqual(t, standard, int64(20_000))
			for _, members := range spellings {
				held := run(members)
				require.InDelta(t, float64(standard)*2.2, float64(held), 3, members)
				require.GreaterOrEqual(t, float64(held), float64(standard)*2.2-2, members)
			}
		})
	}
}

// TestClaudePlatformSurchargesAreCharged relays each client format to every cloud
// platform and settles its receipt with the surcharge of the location it was sent
// to and the speed it reports.
func TestClaudePlatformSurchargesAreCharged(t *testing.T) {
	// Claude Opus 5.6 has the standard price of Opus 5.5 and is fast on Vertex AI only.
	const name = "claude-opus-5-6"
	for _, tc := range []struct {
		label          string
		platform       claudeWirePlatform
		members, extra string
		path           string
		want           int64
	}{
		{"foundry", claudeWireFoundry, "", "", "/anthropic/v1/messages", claudeWireOpus55Quota},
		{"bedrock_global", claudeWireBedrock, "", "", "/model/global.anthropic.claude-opus-5-6", claudeWireOpus55Quota},
		{"vertex_global", claudeWireVertexGlobal, "", "", "/locations/global/publishers/anthropic/models/" + name, claudeWireOpus55Quota},
		{"vertex_us", claudeWireVertexUS, "", "", "/locations/us/publishers/anthropic/models/" + name, claudeWireOpus55Quota * 11 / 10},
		{"vertex_global_fast", claudeWireVertexGlobal, `,"speed":"fast"`, `,"speed":"fast"`, "/locations/global/", claudeWireOpus55Quota * 2},
		{"vertex_us_fast", claudeWireVertexUS, `,"speed":"fast"`, `,"speed":"fast"`, "/locations/us/", claudeWireOpus55Quota * 22 / 10},
	} {
		for _, format := range claudeWireFormats {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.label, format.name, stream), func(t *testing.T) {
					result := runClaudeWire(t, claudeWireCase{platform: tc.platform, format: format, stream: stream,
						model: name, members: tc.members, usage: claudeWireUsage(tc.extra)})
					require.Nil(t, result.apiErr, "%v", result.apiErr)
					require.EqualValues(t, 1, result.calls)
					require.Contains(t, result.path, tc.path)
					require.Equal(t, tc.members != "", strings.Contains(string(result.body), `"speed":"fast"`), "the provider receives the requested speed")
					require.NotContains(t, strings.Join(result.headers.Values("anthropic-beta"), ","), anthropic.AnthropicBetaFastMode, "only Claude Opus 5 needs the beta flag")
					require.InDelta(t, tc.want, result.charged, 1)
					require.GreaterOrEqual(t, result.charged, tc.want)
				})
			}
		}
	}
}

// TestClaudeFastSpeedAtOperatorPricesIsChargedExactly proves that fast work costs the
// published multiple of the operator's own price, also for a model whose price only
// the operator can state, instead of the whole reservation.
func TestClaudeFastSpeedAtOperatorPricesIsChargedExactly(t *testing.T) {
	for _, name := range []string{"claude-opus-5-6", "claude-fable-5-2"} {
		for _, format := range claudeWireFormats {
			t.Run(name+"/"+format.name, func(t *testing.T) {
				result := runClaudeWire(t, claudeWireCase{platform: claudeWireVertexGlobal, format: format, model: name,
					members: `,"speed":"fast"`, usage: claudeWireUsage(`,"speed":"fast"`),
					prepare: func(_ *gin.Context, channel *model.Channel) {
						raw, err := json.Marshal(map[string]model.ModelConfigLocal{name: {Ratio: 2, CompletionRatio: 5, CachedInputRatio: .1, CacheWrite5mRatio: 2.5, CacheWrite1hRatio: 4}})
						require.NoError(t, err)
						configs := string(raw)
						channel.ModelConfigs = &configs
					}})
				require.Nil(t, result.apiErr, "%v", result.apiErr)
				require.InDelta(t, 2*claudeWireOpus55Quota, result.charged, 1)
				require.GreaterOrEqual(t, result.charged, int64(2*claudeWireOpus55Quota))
				require.Greater(t, result.held, result.charged, "the reservation covers the fast price")
			})
		}
	}
}

// TestClaudeUnservedProcessingIsRefusedBeforeDispatch proves a control that the
// channel's platform does not serve is a 400 on every client format, without a
// provider call and without a charge.
func TestClaudeUnservedProcessingIsRefusedBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		label         string
		platform      claudeWirePlatform
		model         string
		members, want string
	}{
		{"first_party_fast_opus56", claudeWireFirstParty, "claude-opus-5-6", `,"speed":"fast"`, "fast mode"},
		{"first_party_fast_sonnet56", claudeWireFirstParty, "claude-sonnet-5-6", `,"speed":"fast"`, "fast mode"},
		{"first_party_unknown_speed", claudeWireFirstParty, "claude-opus-5-5", `,"speed":"turbo"`, "speed must be"},
		{"bedrock_fast", claudeWireBedrock, "claude-opus-5-5", `,"speed":"fast"`, "fast mode"},
		{"bedrock_geo", claudeWireBedrock, "claude-opus-5-5", `,"inference_geo":"us"`, "inference_geo"},
		{"foundry_fast", claudeWireFoundry, "claude-opus-5-5", `,"speed":"fast"`, "-fast"},
		{"foundry_geo", claudeWireFoundry, "claude-opus-5-5", `,"inference_geo":"us"`, "inference_geo"},
		{"vertex_fast_opus55", claudeWireVertexGlobal, "claude-opus-5-5", `,"speed":"fast"`, "fast mode"},
		{"vertex_geo", claudeWireVertexGlobal, "claude-opus-5-6", `,"inference_geo":"us"`, "inference_geo"},
	} {
		for _, format := range claudeWireFormats {
			variants := map[string]string{"root": tc.members}
			if format.name == "chat" {
				variants["extra_body"] = `,"extra_body":{` + strings.TrimPrefix(tc.members, ",") + `}`
			}
			for variant, members := range variants {
				t.Run(fmt.Sprintf("%s/%s/%s", tc.label, format.name, variant), func(t *testing.T) {
					result := runClaudeWire(t, claudeWireCase{platform: tc.platform, format: format,
						model: tc.model, members: members, usage: claudeWireUsage("")})
					require.NotNil(t, result.apiErr)
					require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode, "%v", result.apiErr)
					require.ErrorContains(t, result.apiErr.RawError, tc.want)
					require.Zero(t, result.calls, "an unserved control must not reach the provider")
					require.Zero(t, result.charged)
				})
			}
		}
	}
}
