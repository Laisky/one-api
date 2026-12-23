package router

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// e2eGatewayTool is the alias with which a request asks for the gateway's own tool.
const e2eGatewayTool = "e2e-kb.lookup"

// runE2ELoopRetry sends a request with a gateway tool whose first round fails on the first
// channel; the second channel answers without calling the tool. Parameters: t owns the
// fixture, protocol and stream select the request, backup says whether there is a second
// channel and fail answers the first channel's call. Returns: the observed run.
func runE2ELoopRetry(t *testing.T, protocol string, stream, backup bool, fail func() e2eReply) e2eRetryRun {
	t.Helper()
	host := e2ePaidHosts[0]
	admitted := &model.Channel{}
	require.NoError(t, admitted.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{e2eGatewayTool: {}}}))
	channels := append([]e2eChannel(nil), host.channels...)
	if !backup {
		channels = channels[:1]
	}
	for i := range channels {
		channels[i].Config = admitted.Config
	}
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		if call.Credential == host.primary {
			return fail()
		}
		return e2eSuccess(call, host.model, "", host.backupReceipt)
	}, channels...)
	server := &model.MCPServer{Name: "e2e-kb", Status: model.MCPServerStatusEnabled, BaseURL: "https://mcp.example.test", ToolWhitelist: model.JSONStringSlice{"lookup"}}
	require.NoError(t, model.DB.Create(server).Error)
	require.NoError(t, model.DB.Create(&model.MCPTool{ServerId: server.Id, Name: "lookup", Description: "Looks up", Status: 1,
		InputSchema: `{"type":"object","properties":{"q":{"type":"string"}}}`}).Error)

	tool := `{"type":"` + e2eGatewayTool + `"}`
	if protocol == e2eMessages {
		tool = `{"type":"` + e2eGatewayTool + `","name":"lookup"}`
	}
	before := env.ledger(t)
	path, body := e2eClientRequest(protocol, host.model, stream, `,"tools":[`+tool+`]`)
	run := e2eRetryRun{env: env, before: before, res: env.post(t, path, body)}
	run.first, run.second = env.upstream.callsFor(host.primary), env.upstream.callsFor(host.secondary)
	require.Len(t, run.first, 1, "one call per attempt; body=%s", run.res.Body)
	sent, err := json.Marshal(run.first[0].Body["tools"])
	require.NoError(t, err)
	require.NotContains(t, string(sent), e2eGatewayTool, "the gateway runs the tool, so the provider sees a function")
	require.Contains(t, string(sent), "lookup")
	return run
}

// TestE2ERetryOfFirstToolLoopRound checks that a gateway tool loop whose first round fails
// follows the retry rules of a plain request: possible work is charged once, on its own
// channel, before another channel answers, and an error that the provider reported itself
// is free.
func TestE2ERetryOfFirstToolLoopRound(t *testing.T) {
	host := e2ePaidHosts[0]
	const page, failure = "<html><body>gateway error</body></html>", `{"error":{"message":"e2e provider failure","type":"server_error","code":"server_error"}}`
	for _, tc := range []struct {
		name, reason string
		fail         func() e2eReply
	}{
		// The loop settles an answer that nobody can read, so the label is its own.
		{"unreadable_200", "unreadable", func() e2eReply { return e2eReply{Body: page} }},
		{"cut_200", "unreadable", func() e2eReply { return e2eReply{Body: `{"id":"resp_1","object":"response","output":[`} }},
		{"connection_lost", "abandoned_attempt_connection_lost", e2eDropConnection},
		{"gateway_503_page", "abandoned_attempt_provider_answer_lost", func() e2eReply { return e2eReply{Status: 503, ContentType: "text/html", Body: page} }},
		{"gateway_500_page", "abandoned_attempt_provider_answer_lost", func() e2eReply { return e2eReply{Status: 500, ContentType: "text/html", Body: page} }},
		{"output_rejected_400", "abandoned_attempt_generated_output_rejected", func() e2eReply {
			return e2eReply{Status: 400, Body: `{"error":{"message":"generated output that could not be parsed","type":"invalid_request_error","code":"output_parse_failed"}}`}
		}},
		{"provider_error_500", "", func() e2eReply { return e2eReply{Status: 500, Body: failure} }},
		{"provider_error_429", "", func() e2eReply { return e2eReply{Status: 429, Body: failure} }},
		{"provider_error_in_200", "", func() e2eReply { return e2eReply{Body: failure} }},
	} {
		for _, protocol := range e2eProtocols {
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				run := runE2ELoopRetry(t, protocol, false, true, tc.fail)
				require.Equal(t, http.StatusOK, run.res.Code, "body=%s", run.res.Body)
				require.Len(t, run.second, 1)
				hold := run.before.UserQuota - run.first[0].UserQuota
				require.Positive(t, hold)
				if tc.reason == "" {
					run.requireAttempts(t, []int64{host.backupCharge}, []int{host.channels[1].ID}, []string{""})
					return
				}
				charge, reason := hold, tc.reason
				if reason == "unreadable" {
					rows := run.env.logs(t, run.res.RequestID)
					require.NotEmpty(t, rows)
					charge, reason = int64(rows[0].Quota), e2eEstimateReason(rows[0])
					require.GreaterOrEqual(t, charge, hold, "an estimate never costs less than the reservation")
					require.NotEmpty(t, reason, "the charge is labeled as an estimate")
				}
				run.requireAttempts(t, []int64{charge, host.backupCharge}, []int{host.channels[0].ID, host.channels[1].ID}, []string{reason, ""})
			})
		}
	}
}
