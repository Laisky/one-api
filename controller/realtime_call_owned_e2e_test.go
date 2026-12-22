package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// callOtherUser is another user of the same gateway.
const callOtherUser = 9799

// callTestPath is the path of the call at the gateway.
var callTestPath = "/calls/" + callTestID

// control sends a JSON control request about the call.
func (e *callEnv) control(action, body string, user int) callAnswer {
	e.t.Helper()
	return e.request(callTestPath+"/"+action, "application/json", body, user)
}

// TestRealtimeCallOwnerHangsUp checks that only the owner can end a call through the
// gateway, that its usage is then settled, and that the ended call takes no more requests.
func TestRealtimeCallOwnerHangsUp(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.script = func(peer *callPeer, _ int) { peer.say(realtimeDone("r1")); peer.idle() }
	env.start()
	env.awaitRow("the receipt is stored", func(row model.LiveSession) bool { return row.CommittedQuota >= realtimeTestReceipt })
	for _, action := range []string{"hangup", "refer"} {
		answer := env.control(action, `{"target_uri":"tel:+15550100"}`, callOtherUser)
		require.Equal(t, http.StatusNotFound, answer.status, answer.body)
		require.Contains(t, answer.body, "session_not_found")
		require.Empty(t, env.seen(action), "a stranger's request never reaches the provider")
	}
	require.Equal(t, http.StatusNotFound, env.request("/calls/rtc_other/hangup", "", "", 0).status)
	answer := env.control("hangup", "", 0)
	require.Equal(t, http.StatusOK, answer.status, answer.body)
	used, _, _ := env.finish()
	require.Equal(t, realtimeTestReceipt, used)
	require.Equal(t, http.StatusConflict, env.control("hangup", "", 0).status)
	env.requireSecretsHidden(answer)
}

// callSocket opens the owner's own connection to the call. Parameters: user overrides the
// caller when positive. Returns: the connection, or nil and the refused answer.
func (e *callEnv) callSocket(user string) (*websocket.Conn, *http.Response) {
	e.t.Helper()
	header := http.Header{}
	if user != "" {
		header.Set("X-Test-User", user)
	}
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(e.gateway, "http")+"/v1/realtime?call_id="+callTestID, header)
	if err != nil {
		return nil, response
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	require.NoError(e.t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	return conn, nil
}

// readUntilClosed returns everything that the gateway sends until it closes the connection.
func readUntilClosed(conn *websocket.Conn) string {
	var seen strings.Builder
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			return seen.String() + err.Error()
		}
		seen.Write(message)
	}
}

// TestRealtimeCallOwnerConnection checks the owner's server-side connection to its call:
// provider events pass, another model is refused, nothing is charged twice, and closing it
// ends neither the call nor its metering.
func TestRealtimeCallOwnerConnection(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	heard := make(chan map[string]any, 10)
	env.script = func(peer *callPeer, n int) {
		if n == 1 {
			// The gateway's connection sees every response as well.
			for len(env.seen("attach")) < 2 {
				time.Sleep(time.Millisecond)
			}
			peer.say(realtimeDone("r1"))
			peer.idle()
			return
		}
		peer.say(realtimeDone("r1"))
		for event := range peer.events {
			heard <- event
			if event["type"] == "response.create" {
				peer.idle()
				return
			}
		}
	}
	env.start()
	conn, response := env.callSocket("")
	require.Nil(t, response)
	require.NotNil(t, conn)
	// The scripted provider states the session only when asked.
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.update","session":{"type":"realtime","instructions":"x"}}`)))
	var seen []string
	for len(seen) < 2 {
		_, message, err := conn.ReadMessage()
		require.NoError(t, err)
		var event map[string]any
		require.NoError(t, json.Unmarshal(message, &event))
		seen = append(seen, event["type"].(string))
	}
	require.Equal(t, []string{"session.updated", "response.done"}, seen)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(realtimeCreate)))
	require.Equal(t, "response.create", (<-heard)["type"])
	// The model of the call is what it is billed as.
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.update","session":{"type":"realtime","model":"gpt-other"}}`)))
	refused := readUntilClosed(conn)
	require.Contains(t, refused, "model_switch_denied")
	require.Equal(t, model.LiveSessionActive, env.awaitRow("the receipt is stored once", func(row model.LiveSession) bool {
		return row.CommittedQuota == realtimeTestReceipt
	}).State)
	require.Empty(t, env.seen("hangup"))
	env.endCall()
	used, _, _ := env.finish()
	require.Equal(t, realtimeTestReceipt, used)

	_, response = env.callSocket("")
	require.Equal(t, http.StatusConflict, response.StatusCode, "the call has ended")
	_, response = env.callSocket("9799")
	require.Equal(t, http.StatusNotFound, response.StatusCode, "the call belongs to somebody else")
}

// TestRealtimeCallAcceptsIncoming checks an incoming SIP call: the channel whose project
// received it is found, the model is mapped, and the call is metered and charged exactly.
func TestRealtimeCallAcceptsIncoming(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota, func(channel *model.Channel) {
		mapping := `{"voice-alias":"gpt-realtime"}`
		channel.ModelMapping = &mapping
	})
	// Another project is asked first and does not know the call.
	env.addChannel(9704, "018f0000-0000-7000-8000-000000009704", liveTestOtherKey, 5, env.api.URL)
	env.setChannel(9704, env.api.URL, liveTestOtherKey, "voice-alias")
	env.answers["accept"] = func(w http.ResponseWriter, n int) bool {
		if n == 1 {
			w.WriteHeader(http.StatusNotFound)
		}
		return n == 1
	}
	env.script = callResponds
	answer := env.control("accept", `{"type":"realtime","model":"voice-alias","instructions":"Greet the caller."}`, 0)
	require.Equal(t, http.StatusOK, answer.status, answer.body)
	require.Empty(t, answer.body)
	require.Eventually(t, func() bool {
		var user model.User
		return model.DB.First(&user, env.userID).Error == nil && user.Quota == callTestQuota-realtimeTestReceipt
	}, 10*time.Second, 5*time.Millisecond)
	row := env.awaitRow("the call is settled", func(row model.LiveSession) bool { return row.State == model.LiveSessionSettled })
	require.Equal(t, model.LiveTransportSIP, row.Transport)
	require.Equal(t, callTestID, row.ProviderSessionID)
	accepted := env.seen("accept")
	require.Len(t, accepted, 2)
	require.Equal(t, "Bearer "+liveTestOtherKey, accepted[0].credential)
	require.Equal(t, "Bearer "+liveTestProviderKey, accepted[1].credential)
	require.JSONEq(t, `{"type":"realtime","model":"gpt-realtime","instructions":"Greet the caller."}`, accepted[1].body)
	require.LessOrEqual(t, accepted[1].balance, callTestQuota-realtimeTestEstimate)
}

// TestRealtimeCallAcceptRefusals checks the acceptances that start nothing and cost
// nothing.
func TestRealtimeCallAcceptRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		body             string
		provider, status int
		want             string
	}{
		"unknown call":     {callConversation, 404, 404, ""},
		"already answered": {callConversation, 409, 409, ""},
		"transcription":    {callTranscribing, 0, 400, "invalid_session_type"},
		"no model":         {`{"type":"realtime"}`, 0, 400, "missing_model"},
		"hosted tool":      {`{"model":"gpt-realtime","tools":[{"type":"web_search"}]}`, 0, 400, "unpriced_tool"},
		"no session":       {``, 0, 400, "invalid_session"},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota)
			env.answers["accept"] = func(w http.ResponseWriter, _ int) bool { w.WriteHeader(tc.provider); return true }
			answer := env.control("accept", tc.body, 0)
			require.Equal(t, tc.status, answer.status, answer.body)
			require.Contains(t, answer.body, tc.want)
			env.requireWallet(0)
			require.Empty(t, env.seen("attach"))
			require.Equal(t, tc.provider != 0, len(env.seen("accept")) == 1)
		})
	}
}

// TestRealtimeCallAcceptAnswerLost checks an acceptance without an answer. The person who
// dialed may be talking, so the call is ended and charged for as long as it can have run.
func TestRealtimeCallAcceptAnswerLost(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.join()
	env.answers["accept"] = func(w http.ResponseWriter, _ int) bool {
		conn, _, err := w.(http.Hijacker).Hijack()
		require.NoError(t, err)
		_ = conn.Close()
		return true
	}
	answer := env.control("accept", callConversation, 0)
	require.Equal(t, http.StatusBadGateway, answer.status, answer.body)
	used, metadata, row := env.finish()
	require.Len(t, env.seen("accept"), 1, "a call that may run is never accepted twice")
	require.Equal(t, realtimeTestEstimate, used, "the unobserved start costs one estimate")
	require.Equal(t, realtime.ReasonUnobservedResponse, metadata["billing_estimate_reason"])
	require.Equal(t, callTestID, row.ProviderSessionID)
	require.NotEmpty(t, env.seen("hangup"))
}

// TestRealtimeCallAcceptUnobservable checks an accepted call that the gateway cannot
// observe: it is hung up, charged for the unobserved time, and the caller is told.
func TestRealtimeCallAcceptUnobservable(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.Call.Opening, timings.Call.Sideband.SettleIn = 200*time.Millisecond, 400*time.Millisecond
	})
	env := newCallEnv(t, callTestQuota)
	env.answers["attach"] = func(w http.ResponseWriter, _ int) bool { w.WriteHeader(http.StatusForbidden); return true }
	answer := env.control("accept", callConversation, 0)
	require.Equal(t, http.StatusBadGateway, answer.status, answer.body)
	require.Contains(t, answer.body, "metering_lost")
	used, _, _ := env.finish()
	require.Equal(t, realtimeTestEstimate, used)
	require.Len(t, env.seen("hangup"), 1)
}

// TestRealtimeCallRejectsIncoming checks that a caller can decline an incoming call, whose
// channel is found by asking, at no cost.
func TestRealtimeCallRejectsIncoming(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.addChannel(9704, "018f0000-0000-7000-8000-000000009704", liveTestOtherKey, 5, env.api.URL)
	env.setChannel(9704, env.api.URL, liveTestOtherKey, "gpt-realtime")
	env.answers["reject"] = func(w http.ResponseWriter, n int) bool {
		if n == 1 {
			w.WriteHeader(http.StatusNotFound)
		}
		return n == 1
	}
	answer := env.control("reject", `{"status_code":486}`, 0)
	require.Equal(t, http.StatusOK, answer.status, answer.body)
	rejected := env.seen("reject")
	require.Len(t, rejected, 2)
	require.JSONEq(t, `{"status_code":486}`, rejected[1].body)

	env.answers["reject"] = func(w http.ResponseWriter, _ int) bool { w.WriteHeader(http.StatusNotFound); return true }
	answer = env.control("reject", "", 0)
	require.Equal(t, http.StatusNotFound, answer.status, answer.body)
	require.Contains(t, answer.body, "session_not_found")
	rejected = env.seen("reject")
	require.Len(t, rejected, 4)
	require.Empty(t, rejected[3].body, "the provider's default status is used")
	env.requireWallet(0)
}

// TestRealtimeCallRefer checks that the owner can transfer its call, and that a refusal of
// the provider reaches it.
func TestRealtimeCallRefer(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.answers["refer"] = func(w http.ResponseWriter, n int) bool {
		if n == 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad target","code":"invalid_target"}}`)
		}
		return n == 2
	}
	require.Equal(t, http.StatusOK, env.control("accept", callConversation, 0).status)
	answer := env.control("refer", `{"target_uri":"tel:+15550100"}`, 0)
	require.Equal(t, http.StatusOK, answer.status, answer.body)
	require.JSONEq(t, `{"target_uri":"tel:+15550100"}`, env.seen("refer")[0].body)
	answer = env.control("refer", `{"target_uri":"x"}`, 0)
	require.Equal(t, http.StatusBadRequest, answer.status)
	require.Contains(t, answer.body, "invalid_target")
	require.Equal(t, http.StatusBadRequest, env.control("refer", `{`, 0).status)
	require.Len(t, env.seen("refer"), 2)
	env.endCall()
	used, _, _ := env.finish()
	require.Zero(t, used)
}

// TestRealtimeCallIsNoLiveSession checks that the control endpoints of Realtime calls do
// not reach a GPT-Live session, although both are stored in the same table.
func TestRealtimeCallIsNoLiveSession(t *testing.T) {
	env := newCallEnv(t, callTestQuota)
	env.seedCall(model.LiveSessionActive, func(row *model.LiveSession) { row.Surface = "" })
	answer := env.control("hangup", "", 0)
	require.Equal(t, http.StatusNotFound, answer.status, answer.body)
	require.Empty(t, env.seen("hangup"))
}
