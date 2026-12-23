package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/relay/channeltype"
)

// e2eVideoCharge is the price of the four-second 720p sora-2 job of these tests:
// 4 s x $0.10 x 500,000 quota per dollar.
const e2eVideoCharge = int64(200_000)

// e2eVideoBody creates that job.
const e2eVideoBody = `{"model":"sora-2","prompt":"a boat","seconds":"4","size":"1280x720"}`

// e2eVideoEnv builds a gateway with one OpenAI video channel and a backup. Parameters: t
// owns the fixture and respond answers the first channel. Returns: the gateway.
func e2eVideoEnv(t *testing.T, respond e2eResponder) *e2eEnv {
	t.Helper()
	return newE2EEnv(t, func(call e2eCall) e2eReply {
		if call.Credential != e2eNativeKey {
			return e2eReply{Body: `{"id":"video_backup","object":"video","status":"queued"}`}
		}
		return respond(call)
	},
		e2eChannel{ID: 939701, Type: channeltype.OpenAI, Key: e2eNativeKey, Priority: 10, BaseURL: e2eNativeOpenAIBase, Models: "sora-2"},
		e2eChannel{ID: 939702, Type: channeltype.OpenAI, Key: e2eNativeBackupKey, Priority: 5, BaseURL: e2eNativeOpenAIBase, Models: "sora-2"})
}

// TestE2EVideoCreationWithUnknownOutcomeIsCharged checks that a creation which may have
// left a job at the provider keeps its price as a labelled charge and is not replayed.
func TestE2EVideoCreationWithUnknownOutcomeIsCharged(t *testing.T) {
	cases := map[string]struct {
		reason  string
		respond e2eResponder
	}{
		"connection_lost": {"video_creation_connection_lost", func(e2eCall) e2eReply { return e2eDropConnection() }},
		"gateway_page": {"video_creation_outcome_unknown", func(e2eCall) e2eReply {
			return e2eReply{Status: http.StatusGatewayTimeout, ContentType: "text/html", Body: "<html></html>"}
		}},
		"provider_500": {"video_creation_outcome_unknown", func(call e2eCall) e2eReply { return e2eProviderError(call, 500, "sora-2", nil) }},
		"provider_409": {"video_creation_outcome_unknown", func(call e2eCall) e2eReply { return e2eProviderError(call, 409, "sora-2", nil) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := e2eVideoEnv(t, tc.respond)
			before := env.ledger(t)
			res := env.post(t, "/v1/videos", e2eVideoBody)
			require.GreaterOrEqual(t, res.Code, 400, "body=%s", res.Body)
			require.Empty(t, env.upstream.callsFor(e2eNativeBackupKey), "a second job must not be created")
			row := env.requireSettled(t, res, before, e2eVideoCharge, true)
			require.Equal(t, tc.reason, e2eEstimateReason(row))
		})
	}
}

// TestE2EVideoCreationRefusedIsRefunded checks that a definitive refusal costs nothing and
// lets the backup channel create the job.
func TestE2EVideoCreationRefusedIsRefunded(t *testing.T) {
	env := e2eVideoEnv(t, func(call e2eCall) e2eReply { return e2eProviderError(call, http.StatusTooManyRequests, "sora-2", nil) })
	before := env.ledger(t)
	res := env.post(t, "/v1/videos", e2eVideoBody)
	require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
	row := env.requireSettled(t, res, before, e2eVideoCharge, false)
	require.Equal(t, 939702, row.ChannelId)

	env = e2eVideoEnv(t, func(call e2eCall) e2eReply { return e2eProviderError(call, http.StatusBadRequest, "sora-2", nil) })
	before = env.ledger(t)
	env.requireNothingCharged(t, env.post(t, "/v1/videos", e2eVideoBody), before)
}

// failingWriter is a client that disconnected before the answer was written.
type failingWriter struct{ *httptest.ResponseRecorder }

// Write reports the lost client. Parameter p is dropped.
func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("client disconnected") }

// WriteString reports the lost client. Parameter s is dropped.
func (failingWriter) WriteString(string) (int, error) {
	return 0, errors.New("client disconnected")
}

// TestE2EVideoJobIsChargedWhenClientIsGone checks that a job the provider created is
// charged at its exact price although the client never receives the answer, and that a
// client which cancels while the provider works pays for the possible job.
func TestE2EVideoJobIsChargedWhenClientIsGone(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name := map[bool]string{false: "write_failed", true: "cancelled_while_waiting"}[cancelled]
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			env := e2eVideoEnv(t, func(e2eCall) e2eReply {
				if cancelled {
					cancel()
					e2eDropConnection()
				}
				return e2eReply{Body: `{"id":"video_1","object":"video","status":"queued"}`}
			})
			before := env.ledger(t)
			req := httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(e2eVideoBody)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer sk-"+env.key)
			req.Header.Set("Content-Type", "application/json")
			w := failingWriter{httptest.NewRecorder()}
			env.engine.ServeHTTP(w, req)
			drainCriticalTasksForRouter(t)
			res := e2eResult{Code: w.Code, RequestID: w.Header().Get(helper.RequestIdKey)}
			row := env.requireSettled(t, res, before, e2eVideoCharge, cancelled)
			require.Equal(t, 939701, row.ChannelId)
			require.Empty(t, env.upstream.callsFor(e2eNativeBackupKey))
		})
	}
}
