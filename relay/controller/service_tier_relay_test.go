package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// serviceTierRelay describes one request relayed to a loopback provider that
// reports a processing tier, and the observed dispatch and charge.
type serviceTierRelay struct {
	protocol, model string
	// extra is raw JSON members appended to the client body.
	extra string
	// reported is the tier the provider's receipt names; empty omits it.
	reported string
	// inUsage makes the Chat receipt name that tier in its usage object.
	inUsage bool
	// usage is the provider's Responses usage object; empty uses 1,000 input and
	// 100 output tokens.
	usage   string
	stream  bool
	channel int
	group   float64
	balance int64
	configs map[string]model.ModelConfigLocal
	// apiFormat is the channel's upstream format setting (model.ChannelConfig.APIFormat).
	apiFormat string
	// body replaces the default client body, whose model is "alias".
	body string
	// host is the provider base URL the channel is configured with; requests to
	// it still reach the loopback provider. Empty is OpenAI's global endpoint for
	// an OpenAI channel and the loopback address, a third-party host, for others.
	host string
}

// serviceTierOutcome is what one relayed request sent, returned and charged.
type serviceTierOutcome struct {
	calls  int32
	path   string
	sent   map[string]json.RawMessage
	body   string
	apiErr *relaymodel.ErrorWithStatusCode
	charge int64
	logged int64
	// held is the quota reserved before the provider call.
	held int64
	// metadata is the consume log's metadata, nil when nothing was logged.
	metadata model.LogMetadata
}

// serviceTierChatBody renders the provider's Chat receipt for r.
func serviceTierChatBody(r serviceTierRelay, tier string) string {
	usageTier := ""
	if r.inUsage {
		tier, usageTier = "", tier
	}
	return `{"id":"chatcmpl-tier","object":"chat.completion","model":"` + r.model + `"` + tier +
		`,"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ack"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100` + usageTier + `}}`
}

// runServiceTierRelay relays r through the production controller path with real
// quota accounting. Parameters: t is the test and r the scenario. Returns: the
// outcome after all billing work has drained.
func runServiceTierRelay(t *testing.T, r serviceTierRelay) serviceTierOutcome {
	t.Helper()
	if r.balance == 0 {
		r.balance = 50_000_000
	}
	if r.group == 0 {
		r.group = 1
	}
	if r.usage == "" {
		r.usage = `{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}`
	}
	xaiVideoSetup(t, r.balance, false)
	var calls atomic.Int32
	seen, paths := make(chan []byte, 4), make(chan string, 4)
	tier := ""
	if r.reported != "" {
		tier = `,"service_tier":"` + r.reported + `"`
	}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		payload, _ := io.ReadAll(req.Body)
		seen <- payload
		paths <- req.URL.Path
		responses := strings.HasSuffix(req.URL.Path, "/responses")
		response := `{"id":"resp-tier","object":"response","status":"completed","model":"` + r.model + `"` + tier +
			`,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ack"}]}],"usage":` + r.usage + `}`
		if !r.stream {
			w.Header().Set("Content-Type", "application/json")
			if responses {
				_, _ = io.WriteString(w, response)
				return
			}
			_, _ = io.WriteString(w, serviceTierChatBody(r, tier))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if responses {
			_, _ = fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-tier\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":%q,\"service_tier\":\"auto\"}}\n\n", r.model)
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m\",\"output_index\":0,\"content_index\":0,\"delta\":\"ack\"}\n\n")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":"+response+"}\n\n")
			return
		}
		usageTier := ""
		if r.inUsage {
			tier, usageTier = "", tier
		}
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-tier\",\"object\":\"chat.completion.chunk\",\"model\":%q%s,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ack\"},\"finish_reason\":\"stop\"}]}\n\n", r.model, tier)
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-tier\",\"object\":\"chat.completion.chunk\",\"model\":%q%s,\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":100,\"total_tokens\":1100%s}}\n\ndata: [DONE]\n\n", r.model, tier, usageTier)
	}))
	t.Cleanup(upstream.Close)
	previous := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = previous })

	base := upstream.URL
	if r.host == "" && r.channel == channeltype.OpenAI {
		r.host = "https://api.openai.com"
	}
	if r.host != "" {
		base = r.host
		transport, ok := upstream.Client().Transport.(*http.Transport)
		require.True(t, ok)
		transport = transport.Clone()
		transport.TLSClientConfig.ServerName = "example.com" // the loopback certificate's name
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, upstream.Listener.Addr().String())
		}
		client.HTTPClient = &http.Client{Transport: transport}
	}

	path, body := lyriaProtocolRequest(r.protocol, r.stream)
	if r.body != "" {
		body = r.body
	}
	if r.extra != "" {
		body = strings.TrimSuffix(body, "}") + "," + r.extra + "}"
	}
	var local *model.ModelConfigLocal
	if entry, ok := r.configs[r.model]; ok {
		local = &entry
	}
	c, writer, requestID := protocolContext(t, r.channel, r.model, path, body, base, r.balance, r.group, false, local)
	if r.apiFormat != "" {
		c.Set(ctxkey.Config, model.ChannelConfig{APIFormat: r.apiFormat})
	}
	clearNativeSettledLedger(t, requestID)
	outcome := serviceTierOutcome{apiErr: relayLyriaProtocol(c, r.protocol)}
	drainCriticalTasks(t)
	outcome.calls = calls.Load()
	outcome.held = c.GetInt64(ctxkey.PreConsumedQuotaAmount)
	outcome.body = writer.Body.String()
	outcome.charge = r.balance - reloadUserQuota(t)
	if outcome.apiErr == nil {
		outcome.logged = consumeLogQuota(t, requestID)
		var entry model.Log
		require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", requestID, model.LogTypeConsume).First(&entry).Error)
		outcome.metadata = entry.Metadata
	}
	select {
	case payload := <-seen:
		require.NoError(t, json.Unmarshal(payload, &outcome.sent))
		outcome.path = <-paths
	default:
	}
	return outcome
}

// TestServiceTierRelayBillsReportedTier relays priced processing tiers over every
// client protocol and checks the forwarded tier and the exact charge.
// gpt-6-sol costs $2 input and $10 output: 1,000 + 100 tokens are 1,500 quota.
func TestServiceTierRelayBillsReportedTier(t *testing.T) {
	const standard = int64(1_500)
	for _, tc := range []struct {
		name, protocol, requested, reported, sent string
		stream                                    bool
		charge                                    int64
	}{
		{"responses fast", "responses", "fast", "fast", "fast", false, 2 * standard},
		{"responses priority", "responses", "priority", "priority", "priority", false, 2 * standard},
		{"responses fast stream", "responses", "fast", "fast", "fast", true, 2 * standard},
		{"responses fast downgraded", "responses", "fast", "default", "fast", false, standard},
		{"responses fast downgraded stream", "responses", "fast", "default", "fast", true, standard},
		{"responses fast without a reported tier", "responses", "fast", "", "fast", false, 2 * standard},
		{"responses flex", "responses", "flex", "flex", "flex", false, standard / 2},
		{"responses auto", "responses", "auto", "priority", "auto", false, 2 * standard},
		{"responses auto standard", "responses", "auto", "default", "auto", false, standard},
		{"responses auto without a reported tier", "responses", "auto", "", "auto", false, 2 * standard},
		{"responses default", "responses", "default", "default", "default", false, standard},
		{"responses omitted", "responses", "", "default", "default", false, standard},
		{"chat fast", "chat", "fast", "fast", "fast", false, 2 * standard},
		{"chat fast stream", "chat", "fast", "fast", "fast", true, 2 * standard},
		{"chat fast downgraded", "chat", "fast", "default", "fast", false, standard},
		{"chat fast downgraded stream", "chat", "fast", "default", "fast", true, standard},
		{"chat flex", "chat", "flex", "flex", "flex", false, standard / 2},
		{"chat omitted", "chat", "", "default", "default", false, standard},
		{"messages omitted", "messages", "", "default", "default", false, standard},
		{"messages omitted stream", "messages", "", "default", "default", true, standard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := ""
			if tc.requested != "" {
				extra = `"service_tier":"` + tc.requested + `"`
			}
			got := runServiceTierRelay(t, serviceTierRelay{protocol: tc.protocol, model: "gpt-6-sol", extra: extra,
				reported: tc.reported, stream: tc.stream, channel: channeltype.OpenAI})
			require.Nil(t, got.apiErr)
			require.EqualValues(t, 1, got.calls)
			require.Equal(t, "/v1/responses", got.path)
			require.JSONEq(t, `"`+tc.sent+`"`, string(got.sent["service_tier"]))
			require.Contains(t, got.body, "ack")
			require.Equal(t, tc.charge, got.charge)
			require.Equal(t, tc.charge, got.logged)
		})
	}
}
