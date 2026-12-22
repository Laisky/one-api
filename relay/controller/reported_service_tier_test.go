package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestReportedServiceTierObserver checks which tier a third-party body proves, for
// every split of the body into reads, and that the client's bytes never change.
func TestReportedServiceTierObserver(t *testing.T) {
	const events, asJSON = "text/event-stream", "application/json"
	long := strings.Repeat("x", maxObservedTierLine)
	for _, tc := range []struct {
		name, contentType, body, tier string
		channel                       int
	}{
		{name: "document", contentType: asJSON, body: `{"id":"a","usage":{"prompt_tokens":1},"service_tier":"priority"}`, tier: "priority"},
		{name: "large document", contentType: asJSON, body: `{"data":"` + strings.Repeat(long, 3) + `","service_tier":"priority"}`, tier: "priority"},
		{name: "no tier", contentType: asJSON, body: `{"id":"a"}`},
		{name: "tier inside content", contentType: asJSON, body: `{"choices":[{"service_tier":"priority"}]}`},
		{name: "echoed auto", contentType: asJSON, body: `{"service_tier":"auto"}`},
		{name: "not a string", contentType: asJSON, body: `{"service_tier":7}`},
		{name: "last chunk wins", contentType: events, body: "data: {\"service_tier\":\"priority\"}\n\ndata: {\"service_tier\":\"default\"}\n\ndata: [DONE]\n\n", tier: "default"},
		{name: "stream without a content type", body: ": ping\n\ndata: {\"service_tier\":\"priority\"}\r\n\r\n", tier: "priority"},
		{name: "last line without a newline", contentType: events, body: "data: {\"service_tier\":\"flex\"}", tier: "flex"},
		{name: "request echo of a lifecycle event", contentType: events, body: "data: {\"type\":\"response.created\",\"response\":{\"service_tier\":\"default\",\"usage\":null}}\n\n"},
		{name: "terminal event", contentType: events, body: "data: {\"type\":\"response.created\",\"response\":{\"service_tier\":\"default\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"service_tier\":\"priority\",\"usage\":{\"input_tokens\":1}}}\n\n", tier: "priority"},
		{name: "text that mentions the field", contentType: events, body: "data: {\"choices\":[{\"delta\":{\"content\":\"\\\"service_tier\\\":\\\"priority\\\"\"}}]}\n\n"},
		{name: "event after an oversized one", contentType: events, body: "data: {\"service_tier\":\"default\",\"x\":\"" + long + "\"}\n\ndata: {\"service_tier\":\"priority\"}\n\n", tier: "priority"},
		{name: "native receipts are read elsewhere", contentType: asJSON, body: `{"service_tier":"priority"}`, channel: channeltype.OpenAI},
	} {
		for name, reader := range map[string]func(io.Reader) io.Reader{
			"whole": func(r io.Reader) io.Reader { return r }, "halves": iotest.HalfReader, "bytes": iotest.OneByteReader,
		} {
			if name == "bytes" && len(tc.body) > maxObservedTierLine {
				continue // the same boundaries as a short body, only slower
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				if tc.channel == 0 {
					tc.channel = channeltype.OpenAICompatible
				}
				resp := &http.Response{Header: http.Header{"Content-Type": {tc.contentType}}, Body: io.NopCloser(reader(strings.NewReader(tc.body)))}
				observer := observeReportedServiceTier(&metalib.Meta{ChannelType: tc.channel, APIType: channeltype.ToAPIType(tc.channel)}, resp)
				got, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.True(t, bytes.Equal([]byte(tc.body), got), "the client must receive the provider's bytes")
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				var usage relaymodel.Usage
				observer.attach(c, &usage)
				require.Equal(t, tc.tier, usage.ServiceTier)
				again := relaymodel.Usage{ServiceTier: "flex"}
				observer.attach(c, &again)
				require.Equal(t, "flex", again.ServiceTier, "a handler's own receipt wins")
				observer.attach(c, nil)
			})
		}
	}
}

// TestReportedServiceTierObserverBoundsMemory streams one event larger than the
// observer may buffer. The observer keeps at most its bound, still delivers every
// byte, and reads the tier of the events that follow.
func TestReportedServiceTierObserverBoundsMemory(t *testing.T) {
	body := `data: {"padding":"` + strings.Repeat("x", 3*maxObservedTierLine) + "\"}\n\n" + `data: {"service_tier":"priority"}` + "\n\n"
	resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	observer := observeReportedServiceTier(&metalib.Meta{ChannelType: channeltype.OpenAICompatible}, resp)
	require.NotNil(t, observer)
	buffer, delivered := make([]byte, 64<<10), 0
	for {
		n, err := resp.Body.Read(buffer)
		delivered += n
		require.LessOrEqual(t, len(observer.line), maxObservedTierLine)
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			break
		}
	}
	require.Equal(t, len(body), delivered)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	var usage relaymodel.Usage
	observer.attach(c, &usage)
	require.Equal(t, "priority", usage.ServiceTier)
}

// TestUnforwardedServiceTierIsNotCharged converts one Chat request for every channel
// type. The recorded tier, which settlement charges when the receipt names none, must
// be exactly the one the provider request states.
func TestUnforwardedServiceTierIsNotCharged(t *testing.T) {
	forwarded, dropped := 0, 0
	for channel := channeltype.OpenAI; channel < channeltype.Dummy; channel++ {
		const body = `{"model":"alias","messages":[{"role":"user","content":"hi"}],"max_tokens":16,"service_tier":"priority"}`
		c, _, _ := protocolContext(t, channel, "tier-probe", "/v1/chat/completions", body, "https://provider.example", 1_000_000, 1, false, nil)
		info := metalib.GetByContext(c)
		info.OriginModelName, info.ActualModelName = "alias", "tier-probe"
		provider := resolvePricingAdaptor(info)
		if provider == nil {
			continue
		}
		request := &relaymodel.GeneralOpenAIRequest{}
		require.NoError(t, json.Unmarshal([]byte(body), request))
		request.Model = info.ActualModelName
		provider.Init(info)
		reader, err := getRequestBody(c, info, request, provider, false)
		if err != nil {
			continue // the channel does not serve this model or refuses the tier
		}
		sent, err := io.ReadAll(reader)
		require.NoError(t, err)
		stated := info.ServiceTier
		again := &relaymodel.GeneralOpenAIRequest{}
		require.NoError(t, json.Unmarshal([]byte(body), again))
		again.Model, info.ServiceTier = info.ActualModelName, "priority"
		if _, apiErr := prepareMCPChatRound(c, info, provider, again); apiErr == nil {
			require.Equal(t, stated, info.ServiceTier, "a tool round records it too: %s", channeltype.IdToName(channel))
		}
		info.ServiceTier = stated
		if strings.Contains(string(sent), `"service_tier":"priority"`) {
			require.Equal(t, "priority", info.ServiceTier, channeltype.IdToName(channel))
			forwarded++
		} else {
			require.Empty(t, info.ServiceTier, channeltype.IdToName(channel))
			dropped++
		}
	}
	require.Greater(t, forwarded, 10)
	require.Greater(t, dropped, 2)
}

// TestDroppedServiceTierCostsStandard relays a paid tier to a provider whose own
// protocol has no processing tiers. The provider never sees the tier, so every client
// protocol settles at the standard price: 1,000 + 100 tokens are 1,500 quota.
func TestDroppedServiceTierCostsStandard(t *testing.T) {
	const balance = int64(1_000_000)
	for _, endpoint := range []regionalEndpoint{
		{path: "/v1/chat/completions", body: `{"model":"alias","messages":[{"role":"user","content":"hi"}],"max_tokens":128,"service_tier":"priority"}`},
		{path: "/v1/responses", body: `{"model":"alias","input":"hi","max_output_tokens":128,"service_tier":"priority"}`},
	} {
		t.Run(endpoint.path, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			loopbackProvider(t, "application/json", `{"model":"tier-probe","message":{"role":"assistant","content":"ack"},"done":true,"prompt_eval_count":1000,"eval_count":100}`)
			c, _, requestID := protocolContext(t, channeltype.Ollama, "tier-probe", endpoint.path, endpoint.body, "https://provider.example", balance, 1, false,
				&model.ModelConfigLocal{Ratio: 2 * ratio.MilliTokensUsd, CompletionRatio: 5})
			clearNativeSettledLedger(t, requestID)
			require.Nil(t, endpoint.relay(c))
			drainCriticalTasks(t)
			require.EqualValues(t, 1_500, balance-reloadUserQuota(t))
			require.EqualValues(t, 1_500, consumeLogQuota(t, requestID))
		})
	}
}
