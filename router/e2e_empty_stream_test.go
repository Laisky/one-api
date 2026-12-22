package router

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/relay/channeltype"
)

// e2eLostUsage labels the charge of an answer without usage.
const e2eLostUsage = "missing_or_zero_usage_retained_reservation"

// e2eStreamHosts returns the providers of the stream tests: an OpenAI channel with the
// Responses wire, a compatible one that swaps the wires, and one with the shared Chat
// stream handler. It takes no parameters.
func e2eStreamHosts() []e2ePaidHost {
	const modelName = "llama-3.3-70b-versatile"
	groq := func(id int, key string, priority int64) e2eChannel {
		return e2eChannel{ID: id, Type: channeltype.Groq, Key: key, Priority: priority, BaseURL: "https://api.groq.com/openai", Models: modelName,
			ModelConfigs: `{"` + modelName + `":{"ratio":1,"completion_ratio":2}}`}
	}
	return []e2ePaidHost{e2ePaidHosts[0], e2ePaidHosts[1], {
		name: "groq", model: modelName, primary: e2eNativeKey, secondary: e2eNativeBackupKey,
		channels:      []e2eChannel{groq(939691, e2eNativeKey, 10), groq(939692, e2eNativeBackupKey, 5)},
		backupReceipt: e2eUsage{Input: 1000, Output: 200}, backupCharge: 1000 + 200*2,
	}}
}

// e2eStreamReply answers with an event stream. Parameters: body is the raw stream.
func e2eStreamReply(body string) e2eReply {
	return e2eReply{ContentType: "text/event-stream", Body: body}
}

// e2eAnswerStart returns the first events of the provider's success stream, up to and
// including its text. Parameters: call selects the wire and host the provider.
func e2eAnswerStart(call e2eCall, host e2ePaidHost) string {
	full := e2eSuccess(call, host.model, "", host.backupReceipt).Body
	if e2eUpstreamSurface(call.Path) == "responses" {
		return full[:strings.Index(full, "event: response.output_text.done")]
	}
	return full[:strings.Index(full, "\n\n")+2]
}

// TestE2EStreamWithoutAnswer checks a provider that answers a stream request with 200 and
// no event. The client has received nothing yet, so another channel answers; without one
// the client gets an error status and never an empty success. The attempt is charged once
// as a labelled estimate, because the provider may have worked.
func TestE2EStreamWithoutAnswer(t *testing.T) {
	bodies := []struct{ name, body string }{
		{"empty", ""},
		{"keepalives", ": keepalive\n\n: ping\n\nevent: ping\n\n"},
		{"only_done", ": ping\n\ndata: [DONE]\n\n"},
		{"truncated_first_event", "event: response.created\ndata: {\"type\":\"response.created\",\"resp"},
	}
	for _, host := range e2eStreamHosts() {
		for _, protocol := range e2eProtocols {
			for _, tc := range bodies {
				for _, backup := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s/%s/%s/backup=%t", host.name, protocol, tc.name, backup), func(t *testing.T) {
						channels := host.channels
						if !backup {
							channels = channels[:1]
						}
						env := newE2EEnv(t, func(call e2eCall) e2eReply {
							if call.Credential == host.primary {
								return e2eStreamReply(tc.body)
							}
							return e2eSuccess(call, host.model, "", host.backupReceipt)
						}, channels...)
						before := env.ledger(t)
						path, body := e2eClientRequest(protocol, host.model, true, "")
						res := env.post(t, path, body)
						first := env.upstream.callsFor(host.primary)
						require.Len(t, first, 1)
						hold := before.UserQuota - first[0].UserQuota
						require.Positive(t, hold)
						if !backup {
							require.Equal(t, http.StatusBadGateway, res.Code, "body=%s", res.Body)
							require.Contains(t, res.Header.Get("Content-Type"), "application/json")
							require.NotEmpty(t, e2eDecode(t, res.Body)["error"])
							env.requireSettled(t, res, before, hold, true)
							return
						}
						require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
						require.Contains(t, res.Body, "ack")
						require.NotContains(t, res.Body, `"error":{`)
						run := e2eRetryRun{env: env, res: res, before: before}
						run.requireAttempts(t, []int64{hold, host.backupCharge}, []int{channels[0].ID, channels[1].ID},
							[]string{e2eLostUsage, ""})
					})
				}
			}
		}
	}
}

// TestE2EStreamWithoutAnswerCostsPlausibleOutput checks a request without an output limit,
// whose reservation covers little more than the prompt: a stream without an answer also
// costs the output that the provider may have generated, in one final labelled row.
func TestE2EStreamWithoutAnswerCostsPlausibleOutput(t *testing.T) {
	host := e2eStreamHosts()[2] // Responses requests are converted to Chat; 1 per input and 2 per output token
	for path, body := range map[string]string{
		"/v1/responses":        `{"model":"` + host.model + `","input":"hello","stream":true}`,
		"/v1/chat/completions": `{"model":"` + host.model + `","messages":[{"role":"user","content":"hello"}],"stream":true}`,
	} {
		for _, backup := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/backup=%t", path, backup), func(t *testing.T) {
				channels := host.channels
				if !backup {
					channels = channels[:1]
				}
				env := newE2EEnv(t, func(call e2eCall) e2eReply {
					if call.Credential == host.primary {
						return e2eStreamReply("data: [DONE]\n\n")
					}
					return e2eSuccess(call, host.model, "", host.backupReceipt)
				}, channels...)
				before := env.ledger(t)
				res := env.post(t, path, body)
				rows := env.logs(t, res.RequestID)
				require.NotEmpty(t, rows)
				hold := before.UserQuota - env.upstream.callsFor(host.primary)[0].UserQuota
				charge := int64(rows[0].Quota)
				t.Logf("hold %d charge %d", hold, charge)
				require.GreaterOrEqual(t, charge, max(hold, int64(2*config.DefaultMaxToken)))
				if !backup {
					require.Equal(t, http.StatusBadGateway, res.Code, "body=%s", res.Body)
					row := env.requireSettled(t, res, before, charge, true)
					require.Equal(t, e2eLostUsage, e2eEstimateReason(row))
					require.Equal(t, config.DefaultMaxToken, row.CompletionTokens)
					require.Len(t, rows, 1)
					return
				}
				require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
				run := e2eRetryRun{env: env, res: res, before: before}
				run.requireAttempts(t, []int64{charge, host.backupCharge}, []int{channels[0].ID, channels[1].ID}, []string{e2eLostUsage, ""})
			})
		}
	}
}

// TestE2EEmptyStreamWithReceipt checks that a finished answer without any text stays a
// success and costs exactly what its usage receipt states.
func TestE2EEmptyStreamWithReceipt(t *testing.T) {
	for _, host := range e2eStreamHosts() {
		for _, protocol := range e2eProtocols {
			t.Run(host.name+"/"+protocol, func(t *testing.T) {
				env := newE2EEnv(t, func(call e2eCall) e2eReply {
					full := e2eSuccess(call, host.model, "", host.backupReceipt).Body
					if e2eUpstreamSurface(call.Path) != "responses" {
						return e2eStreamReply(full[strings.Index(full, "\n\n")+2:])
					}
					answer := e2eResponsesJSON(host.model, "completed", "", host.backupReceipt, "")
					answer = answer[:strings.Index(answer, `"output":[`)] + `"output":[],` + answer[strings.Index(answer, `"usage":`):]
					return e2eStreamReply(full[:strings.Index(full, "event: response.output_item.added")] +
						"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":" + answer + "}\n\n")
				}, host.channels...)
				before := env.ledger(t)
				path, body := e2eClientRequest(protocol, host.model, true, "")
				res := env.post(t, path, body)
				require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
				require.Contains(t, res.Body, map[string]string{e2eChat: "data: [DONE]", e2eResponses: "event: response.completed", e2eMessages: "event: message_stop"}[protocol])
				require.NotContains(t, res.Body, `"error":{`)
				require.Empty(t, env.upstream.callsFor(host.secondary))
				env.requireSettled(t, res, before, host.backupCharge, false)
			})
		}
	}
}

// TestE2EBrokenStreamEndsWithError checks a stream that breaks after the client received
// text: it ends with the error event of the client's protocol and never like a finished
// answer. The delivered work stays charged once and no other channel is asked.
func TestE2EBrokenStreamEndsWithError(t *testing.T) {
	stated := map[bool]string{
		true:  "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":5,\"response\":{\"id\":\"resp_e2e\",\"object\":\"response\",\"created_at\":1767225600,\"status\":\"failed\",\"output\":[],\"error\":{\"code\":\"server_error\",\"message\":\"synthetic overload\"}}}\n\n",
		false: "data: {\"error\":{\"message\":\"synthetic overload\",\"type\":\"server_error\"}}\n\ndata: [DONE]\n\n",
	}
	for _, host := range e2eStreamHosts() {
		for _, protocol := range e2eProtocols {
			for _, kind := range []string{"cut", "cut_inside_event", "stated_error"} {
				t.Run(host.name+"/"+protocol+"/"+kind, func(t *testing.T) {
					env := newE2EEnv(t, func(call e2eCall) e2eReply {
						return e2eStreamReply(e2eAnswerStart(call, host) + map[string]string{
							"cut_inside_event": "data: {\"id\":\"x\",\"obj",
							"stated_error":     stated[e2eUpstreamSurface(call.Path) == "responses"],
						}[kind])
					}, host.channels...)
					before := env.ledger(t)
					path, body := e2eClientRequest(protocol, host.model, true, "")
					res := env.post(t, path, body)
					require.Equal(t, http.StatusOK, res.Code)
					require.Contains(t, res.Body, "ack")
					require.Empty(t, env.upstream.callsFor(host.secondary), "a delivered answer must not be replayed")
					for _, end := range []string{"data: [DONE]", "response.completed", "message_stop"} {
						require.NotContains(t, res.Body, end, "a broken answer must not look finished")
					}
					events := e2eParseSSE(t, res.Body)
					last := events[len(events)-1]
					payload := e2eDecode(t, last.Data)
					switch protocol {
					case e2eChat:
						require.Empty(t, last.Event)
						require.IsType(t, map[string]any{}, payload["error"])
						require.NotEmpty(t, payload["error"].(map[string]any)["message"])
						require.NotContains(t, payload, "choices")
					case e2eResponses:
						require.Contains(t, []string{"error", "response.failed"}, last.Event)
						require.Equal(t, last.Event, payload["type"])
					default:
						require.Equal(t, "error", last.Event)
					}
					if kind == "stated_error" {
						require.Contains(t, last.Data, "synthetic overload", "the client learns the provider's own reason")
					}
					require.Equal(t, 1, strings.Count(res.Body, `"error":{`)+strings.Count(res.Body, `"type":"error","sequence_number"`), "one error event")
					charge := before.UserQuota - env.ledger(t).UserQuota
					require.Positive(t, charge)
					env.requireSettled(t, res, before, charge, true)
				})
			}
		}
	}
}

// TestE2ENativeClaudeStreamWithoutEnd checks the pass-through of Claude streams: an empty
// one becomes an error status, and one that breaks after its text ends with one Claude
// error event. Both stay charged once as an estimate.
func TestE2ENativeClaudeStreamWithoutEnd(t *testing.T) {
	const modelName = "claude-sonnet-4-5"
	start := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_e2e\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"" + modelName + "\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ack\"}}\n\n"
	reported := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"synthetic overload\"}}\n\n"
	for name, body := range map[string]string{"empty": "", "cut": start, "provider_error": start + reported} {
		t.Run(name, func(t *testing.T) {
			env := newE2EEnv(t, func(e2eCall) e2eReply { return e2eStreamReply(body) },
				e2eChannel{ID: 939695, Type: channeltype.Anthropic, Key: e2eNativeKey, Priority: 10, BaseURL: "https://api.anthropic.com", Models: modelName})
			before := env.ledger(t)
			path, request := e2eClientRequest(e2eMessages, modelName, true, "")
			res := env.post(t, path, request)
			charge := before.UserQuota - env.ledger(t).UserQuota
			require.Positive(t, charge)
			env.requireSettled(t, res, before, charge, true)
			if name == "empty" {
				require.Equal(t, http.StatusBadGateway, res.Code, "body=%s", res.Body)
				require.NotEmpty(t, e2eDecode(t, res.Body)["error"])
				return
			}
			require.Equal(t, http.StatusOK, res.Code)
			require.Contains(t, res.Body, "ack")
			require.Equal(t, 1, strings.Count(res.Body, "event: error\n"), "body=%s", res.Body)
			require.NotContains(t, res.Body, "message_stop")
		})
	}
}
