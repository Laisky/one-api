package router

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// e2eWatchAudit records the errors that the gateway logs. Call it before newE2EEnv.
// Parameters: t owns the logger swap. Returns: the recorded entries.
func e2eWatchAudit(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.ErrorLevel)
	observed, err := glog.New(glog.WithName("e2e-audit"), glog.WithLevel(glog.LevelError),
		glog.WithZapOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core })))
	require.NoError(t, err)
	previous := logger.Logger
	logger.Logger = observed
	t.Cleanup(func() { logger.Logger = previous })
	return logs
}

// e2eMultipart renders a form upload with one small file. Parameters: fileField and
// fileName describe the file, fields are the other values. Returns: the body and its
// content type.
func e2eMultipart(fileField, fileName string, fields map[string]string) (string, string) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, value := range fields {
		_ = writer.WriteField(name, value)
	}
	file, _ := writer.CreateFormFile(fileField, fileName)
	_, _ = file.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("0", 64)))
	_ = writer.Close()
	return body.String(), writer.FormDataContentType()
}

// e2eLostCase is one request of the lost connection table.
type e2eLostCase struct {
	name, path, body, contentType string
	channelType                   int
	base, model, configs          string
	// single says that a possibly paid request is never replayed on another channel.
	single bool
	// partial says that the charge can be below the reservation.
	partial bool
}

// e2eLostCases returns one request for every relay mode that reserves quota.
func e2eLostCases() []e2eLostCase {
	const openAI, groq = e2eNativeOpenAIBase, "https://api.groq.com/openai"
	upload := func(field, file string, fields map[string]string) e2eLostCase {
		body, contentType := e2eMultipart(field, file, fields)
		return e2eLostCase{body: body, contentType: contentType}
	}
	transcription := upload("file", "speech.mp3", map[string]string{"model": "whisper-1"})
	edit := upload("image", "a.png", map[string]string{"model": "dall-e-2", "prompt": "add a hat"})
	cases := []e2eLostCase{
		{name: "completions", path: "/v1/completions", body: `{"model":"gpt-3.5-turbo-instruct","prompt":"hello","max_tokens":100}`, channelType: channeltype.OpenAI, base: openAI, model: "gpt-3.5-turbo-instruct"},
		{name: "completions_stream", path: "/v1/completions", body: `{"model":"gpt-3.5-turbo-instruct","prompt":"hello","max_tokens":100,"stream":true}`, channelType: channeltype.OpenAI, base: openAI, model: "gpt-3.5-turbo-instruct"},
		{name: "edits", path: "/v1/edits", body: `{"model":"text-davinci-edit-001","input":"helo","instruction":"fix"}`, channelType: channeltype.OpenAI, base: openAI, model: "text-davinci-edit-001"},
		{name: "embeddings", path: "/v1/embeddings", body: `{"model":"text-embedding-3-small","input":"` + strings.Repeat("hello ", 200) + `"}`, channelType: channeltype.OpenAI, base: openAI, model: "text-embedding-3-small"},
		{name: "moderations", path: "/v1/moderations", body: `{"model":"priced-moderation","input":"` + strings.Repeat("hello ", 200) + `"}`, channelType: channeltype.OpenAI, base: openAI, model: "priced-moderation", configs: `{"priced-moderation":{"ratio":1}}`},
		{name: "decisions", path: e2eDecisionsPath, body: e2eDecisionsBody, channelType: channeltype.OpenAI, base: openAI, model: e2eDecisionsModel, single: true},
		{name: "image", path: "/v1/images/generations", body: `{"model":"dall-e-3","prompt":"a boat","size":"1024x1024"}`, channelType: channeltype.OpenAI, base: openAI, model: "dall-e-3"},
		{name: "image_edit", path: "/v1/images/edits", body: edit.body, contentType: edit.contentType, channelType: channeltype.OpenAI, base: openAI, model: "dall-e-2"},
		{name: "speech", path: "/v1/audio/speech", body: `{"model":"tts-1","input":"hello world","voice":"alloy"}`, channelType: channeltype.OpenAI, base: openAI, model: "tts-1", partial: true},
		{name: "speech_gemini", path: "/v1/audio/speech", body: `{"model":"gemini-2.5-flash-preview-tts","input":"hello world","voice":"Kore"}`, channelType: channeltype.Gemini, base: "https://generativelanguage.googleapis.com", model: "gemini-2.5-flash-preview-tts", partial: true},
		{name: "transcription", path: "/v1/audio/transcriptions", body: transcription.body, contentType: transcription.contentType, channelType: channeltype.OpenAI, base: openAI, model: "whisper-1", partial: true},
		{name: "video", path: "/v1/videos", body: e2eVideoBody, channelType: channeltype.OpenAI, base: openAI, model: "sora-2", single: true},
		{name: "rerank_cohere", path: "/v1/rerank", body: `{"model":"rerank-v3.5","query":"q","documents":["a","b"]}`, channelType: channeltype.Cohere, base: "https://api.cohere.ai", model: "rerank-v3.5", single: true},
		{name: "rerank_jina", path: "/v1/rerank", body: `{"model":"jina-reranker-v2-base-multilingual","query":"q","documents":["a","b"]}`, channelType: channeltype.Jina, base: "https://api.jina.ai", model: "jina-reranker-v2-base-multilingual", single: true},
		{name: "ocr", path: "/api/paas/v4/layout_parsing", body: `{"model":"glm-ocr","file":"https://example.com/a.png"}`, channelType: channeltype.Zhipu, base: "https://open.bigmodel.cn", model: "glm-ocr"},
		{name: "voice_clone", path: "/v1/voice/clones", body: `{"model":"glm-tts-clone","voice_name":"v","input":"hello","file_id":"file_1"}`, channelType: channeltype.Zhipu, base: "https://open.bigmodel.cn", model: "glm-tts-clone"},
		{name: "systemone", path: "/v1/systemone", body: `{"model":"jev-latest","state":{"id":1},"questions":{"q":{"type":"noul","instructions":"Is this an object?"}}}`, channelType: channeltype.TypeSafe, base: "https://api.typesafe.example", model: "jev-latest", single: true},
	}
	for _, protocol := range e2eProtocols {
		for _, stream := range []bool{false, true} {
			for _, host := range []e2eLostCase{
				{name: "openai", channelType: channeltype.OpenAI, base: openAI, model: e2eMiniModel},
				{name: "groq", channelType: channeltype.Groq, base: groq, model: "llama-3.1-8b-instant", configs: `{"llama-3.1-8b-instant":{"ratio":1,"completion_ratio":2}}`},
				{name: "anthropic", channelType: channeltype.Anthropic, base: "https://api.anthropic.com", model: "claude-sonnet-4-5"},
			} {
				host.name = fmt.Sprintf("%s/%s/stream=%t", protocol, host.name, stream)
				host.path, host.body = e2eClientRequest(protocol, host.model, stream, "")
				cases = append(cases, host)
			}
		}
	}
	return cases
}

// requireLostAttempts asserts that every call without an answer is charged once, as a
// labelled estimate on its own channel, on every ledger surface, and that no audit error
// was logged. Parameters: t owns assertions, env and res identify the request, before is
// the earlier ledger, holds are the reservations of the calls, partial allows a charge
// below its hold and audit holds the logged errors.
func requireLostAttempts(t *testing.T, env *e2eEnv, res e2eResult, before e2eLedger, holds []int64, partial bool, audit *observer.ObservedLogs) {
	t.Helper()
	var total int64
	charged := map[int]int64{}
	rows := env.logs(t, res.RequestID)
	require.Len(t, rows, len(holds), "one log row per attempt: %+v", rows)
	for i, row := range rows {
		require.Equal(t, model.LogTypeConsume, row.Type, "no provisional row may stay behind: %+v", row)
		require.NotEmpty(t, e2eEstimateReason(row), "the charge is a labelled estimate: %+v", row)
		require.Equal(t, true, row.Metadata[model.LogMetadataKeyEstimatedCharge])
		require.Positive(t, row.Quota)
		if partial {
			require.LessOrEqual(t, int64(row.Quota), holds[i])
		} else {
			require.EqualValues(t, holds[i], row.Quota)
		}
		total += int64(row.Quota)
		charged[row.ChannelId] += int64(row.Quota)
	}
	after := env.ledger(t)
	require.Equal(t, total, before.UserQuota-after.UserQuota, "user balance")
	require.Equal(t, total, before.TokenRemain-after.TokenRemain, "token balance")
	require.Equal(t, total, after.TokenUsed-before.TokenUsed, "token used quota")
	require.Equal(t, total, after.UserUsed-before.UserUsed, "user used quota")
	for id, quota := range charged {
		var channel model.Channel
		require.NoError(t, model.DB.Where("id = ?", id).Take(&channel).Error)
		require.Equal(t, quota, channel.UsedQuota, "used quota of channel %d", id)
	}
	cost, ok := env.requestCost(t, res.RequestID)
	require.True(t, ok, "a charged request has a user_request_costs row")
	require.Equal(t, total, cost)
	require.Empty(t, audit.FilterMessageSnippet("BILLING AUDIT").All(), "a hold that the policy settles needs no audit")
}

// TestE2ELostConnectionIsCharged checks every relay mode against a provider that reads
// the request and closes the connection. Whether another channel is left or not, the
// request leaves only labelled charges behind: no provisional row and no audit error.
func TestE2ELostConnectionIsCharged(t *testing.T) {
	// The gateway measures an upload before it reserves; a shim keeps the test independent
	// of an installed ffprobe.
	probe := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(probe, "ffprobe"), []byte("#!/bin/sh\necho 10\n"), 0o755))
	t.Setenv("PATH", probe+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range e2eLostCases() {
		for _, backup := range []bool{false, true} {
			if backup && tc.name == "systemone" {
				continue // the endpoint has no retry
			}
			t.Run(fmt.Sprintf("%s/backup=%t", tc.name, backup), func(t *testing.T) {
				audit := e2eWatchAudit(t)
				channels := []e2eChannel{{ID: 939901, Type: tc.channelType, Key: e2eNativeKey, Priority: 10, BaseURL: tc.base, Models: tc.model, ModelConfigs: tc.configs}}
				if backup {
					second := channels[0]
					second.ID, second.Key, second.Priority = 939902, e2eNativeBackupKey, 5
					channels = append(channels, second)
				}
				env := newE2EEnv(t, func(e2eCall) e2eReply { return e2eDropConnection() }, channels...)
				before := env.ledger(t)
				header := http.Header{}
				if tc.contentType != "" {
					header.Set("Content-Type", tc.contentType)
				}
				res := env.do(t, http.MethodPost, tc.path, tc.body, header)
				require.GreaterOrEqual(t, res.Code, 500, "body=%s", res.Body)
				env.upstream.mu.Lock()
				calls := append([]e2eCall(nil), env.upstream.calls...)
				env.upstream.mu.Unlock()
				want := 1
				if backup && !tc.single {
					want = 2
				}
				require.Len(t, calls, want, "body=%s", res.Body)
				var holds []int64
				quota := before.UserQuota
				for _, call := range calls {
					holds = append(holds, quota-call.UserQuota)
					quota = call.UserQuota
				}
				requireLostAttempts(t, env, res, before, holds, tc.partial, audit)
			})
		}
	}
}

// TestE2ELostToolLoopRoundIsCharged checks a gateway tool loop whose first round loses its
// connection, with and without another channel that answers.
func TestE2ELostToolLoopRoundIsCharged(t *testing.T) {
	for _, protocol := range e2eProtocols {
		for _, stream := range []bool{false, true} {
			for _, backup := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/backup=%t", protocol, stream, backup), func(t *testing.T) {
					audit := e2eWatchAudit(t)
					run := runE2ELoopRetry(t, protocol, stream, backup, e2eDropConnection)
					hold := run.before.UserQuota - run.first[0].UserQuota
					if !backup {
						requireLostAttempts(t, run.env, run.res, run.before, []int64{hold}, false, audit)
						return
					}
					host := e2ePaidHosts[0]
					run.requireAttempts(t, []int64{hold, host.backupCharge}, []int{host.channels[0].ID, host.channels[1].ID},
						[]string{"abandoned_attempt_connection_lost", ""})
					require.Empty(t, audit.FilterMessageSnippet("BILLING AUDIT").All())
				})
			}
		}
	}
}

// TestE2ELostSignatureReplayIsCharged checks a native Claude request that the provider
// first refuses for its thinking signature and that loses its connection when the gateway
// repeats it without the thinking: the refusal is free, the lost repetition is not.
func TestE2ELostSignatureReplayIsCharged(t *testing.T) {
	const claude = "claude-sonnet-4-5"
	body := `{"model":"` + claude + `","max_tokens":2000,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"c2ln"},{"type":"text","text":"hi"}]},{"role":"user","content":"again"}]}`
	for _, backup := range []bool{false, true} {
		t.Run(fmt.Sprintf("backup=%t", backup), func(t *testing.T) {
			audit := e2eWatchAudit(t)
			channels := []e2eChannel{{ID: 939901, Type: channeltype.Anthropic, Key: e2eNativeKey, Priority: 10, BaseURL: "https://api.anthropic.com", Models: claude}}
			if backup {
				second := channels[0]
				second.ID, second.Priority = 939902, 5
				channels = append(channels, second)
			}
			env := newE2EEnv(t, func(call e2eCall) e2eReply {
				if strings.Contains(string(call.Raw), "signature") {
					return e2eReply{Status: 400, Body: `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature` in `thinking`" + ` block"}}`}
				}
				return e2eDropConnection()
			}, channels...)
			before := env.ledger(t)
			res := env.post(t, "/v1/messages", body)
			require.GreaterOrEqual(t, res.Code, 500, "body=%s", res.Body)
			calls := env.upstream.callsFor("")
			require.Len(t, calls, 2*len(channels))
			holds := []int64{before.UserQuota - calls[1].UserQuota}
			if backup {
				holds = append(holds, calls[1].UserQuota-calls[3].UserQuota)
			}
			requireLostAttempts(t, env, res, before, holds, false, audit)
		})
	}
}

// TestE2EPanicAfterDispatchIsCharged checks that a handler which dies after it sent the
// request, and therefore never settles, still leaves one labelled charge.
func TestE2EPanicAfterDispatchIsCharged(t *testing.T) {
	audit := e2eWatchAudit(t)
	env := newE2EEnv(t, func(e2eCall) e2eReply { return e2eReply{} }, e2ePaidHosts[0].channels...)
	e2eInterceptUpstream(t, func(*http.Request, http.RoundTripper) (*http.Response, error) { panic("defect") })
	for _, protocol := range e2eProtocols {
		before := env.ledger(t)
		path, body := e2eClientRequest(protocol, e2eMiniModel, false, "")
		res := env.post(t, path, body)
		require.Equal(t, http.StatusInternalServerError, res.Code, "body=%s", res.Body)
		charge := before.UserQuota - env.ledger(t).UserQuota
		require.Positive(t, charge)
		row := env.requireSettled(t, res, before, charge, true)
		require.Equal(t, "retained_reservation_unsettled_attempt", e2eEstimateReason(row))
		require.Len(t, env.logs(t, res.RequestID), 1)
	}
	require.Len(t, audit.FilterMessageSnippet("was not reconciled").All(), len(e2eProtocols), "the defect stays visible to operators")
}

// TestE2ELostWebSocketIsCharged checks a Responses WebSocket whose provider reads the
// first response.create event and closes the connection.
func TestE2ELostWebSocketIsCharged(t *testing.T) {
	audit := e2eWatchAudit(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		_, _, _ = conn.ReadMessage()
		_ = conn.UnderlyingConn().Close()
	}))
	t.Cleanup(provider.Close)
	g := newResponseWSGateway(t, e2eChannel{ID: 939901, Type: channeltype.OpenAI, Key: e2eNativeKey, BaseURL: provider.URL + "/api.openai.com", Models: e2eMiniModel})
	before := g.ledger(t)
	conn, status, body := g.dial(t, "?model="+e2eMiniModel, "")
	require.NotNil(t, conn, "%d %s", status, body)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+e2eMiniModel+`","input":"hello","max_output_tokens":100}`)))
	for err := error(nil); err == nil; {
		_, _, err = conn.ReadMessage()
	}
	g.requests.Wait()
	drainCriticalTasksForRouter(t)
	var rows []model.Log
	require.NoError(t, model.LOG_DB.Order("id").Find(&rows).Error)
	require.Len(t, rows, 1, "%+v", rows)
	requireLostAttempts(t, g.e2eEnv, e2eResult{RequestID: rows[0].RequestId}, before, []int64{before.UserQuota - g.ledger(t).UserQuota}, false, audit)
}
