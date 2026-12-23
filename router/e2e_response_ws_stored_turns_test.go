package router

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/state"
)

// responseWSWallet owns every response that the tests of this file create.
var responseWSWallet = state.OwnerScope{UserID: e2eUserID, TokenID: e2eTokenID}

// continueOverHTTP sends one POST /v1/responses that continues a response. Parameters: t
// owns the assertions, previous is the response id and stream asks for a streamed answer.
// Returns: the result and the single provider call, empty when there was none.
func (g *responseWSContinuation) continueOverHTTP(t *testing.T, previous string, stream bool) (e2eResult, e2eCall) {
	t.Helper()
	g.preferred.calls, g.holder.calls = nil, nil
	result := g.post(t, "/v1/responses", `{"model":"gpt-5.6-terra","previous_response_id":"`+previous+`","input":"and now?","max_output_tokens":64,"stream":`+
		strconv.FormatBool(stream)+`}`)
	calls := append(g.preferred.calls, g.holder.calls...)
	require.LessOrEqual(t, len(calls), 1, "%+v", calls)
	if len(calls) == 0 {
		return result, e2eCall{}
	}
	return result, calls[0]
}

// responsesTranscript lists the messages of a provider call as "role: text". Parameters: t
// owns the assertions and call is a Responses request.
func responsesTranscript(t *testing.T, call e2eCall) []string {
	t.Helper()
	encoded, err := json.Marshal(call.Body["input"])
	require.NoError(t, err)
	var items []struct {
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(encoded, &items), "%s", encoded)
	transcript := make([]string, 0, len(items))
	for _, item := range items {
		require.Len(t, item.Content, 1, "%s", encoded)
		transcript = append(transcript, item.Role+": "+item.Content[0].Text)
	}
	return transcript
}

// TestE2EResponsesHTTPContinuesWebSocketResponse proves that an HTTP request which
// continues a response of a WebSocket reaches the channel that holds it, although another
// channel has the higher priority, so that the provider continues it with the whole context.
// Without that channel, another one gets the whole conversation from the gateway's store.
func TestE2EResponsesHTTPContinuesWebSocketResponse(t *testing.T) {
	const create = `,"model":"gpt-5.6-terra"`
	t.Run("on_its_channel", func(t *testing.T) {
		g := newResponseWSContinuation(t, 939951)
		first := g.converse(t, g.onHolder(t), false, responseWSCreate(create))
		before := g.ledger(t)
		result, call := g.continueOverHTTP(t, first.Completed[0], false)
		require.Equal(t, http.StatusOK, result.Code, result.Body)
		require.Equal(t, "sk-ws-holder", call.Credential)
		require.Equal(t, first.Completed[0], call.Body["previous_response_id"])
		row := g.requireSettled(t, result, before, responseWSTerraTurn, false)
		require.Equal(t, g.holderID, row.ChannelId)
	})
	t.Run("on_another_channel", func(t *testing.T) {
		g := newResponseWSContinuation(t, 939953)
		turns := g.converse(t, g.onHolder(t), false, responseWSCreate(create),
			`{"type":"response.create","model":"gpt-5.6-terra","previous_response_id":"`+g.holder.ids+`1","instructions":"be brief",`+
				`"input":[{"role":"user","content":[{"type":"input_text","text":"a second question"}]}]}`)
		require.Len(t, turns.Completed, 2)
		g.disableHolder(t)
		for _, streamed := range []bool{false, true} {
			conversation := []string{"user: hello", "assistant: answer 1", "user: a second question", "assistant: answer 2"}
			previous := turns.Completed[1]
			// The first answer has an id of the gateway and continues all turns before it.
			for _, stream := range []bool{streamed, !streamed} {
				result, call := g.continueOverHTTP(t, previous, stream)
				require.Equal(t, http.StatusOK, result.Code, result.Body)
				require.Equal(t, "sk-ws-preferred", call.Credential)
				require.NotContains(t, call.Body, "previous_response_id")
				conversation = append(conversation, "user: and now?")
				require.Equal(t, conversation, responsesTranscript(t, call))
				conversation = append(conversation, "assistant: ack")
				previous = regexp.MustCompile(`"id": ?"(resp_[0-9a-f]{32})"`).FindStringSubmatch(result.Body)[1]
			}
		}
	})
	t.Run("of_another_key", func(t *testing.T) {
		g := newResponseWSContinuation(t, 939955)
		id := g.holder.ids + "7"
		unknown, _ := g.continueOverHTTP(t, id, false)
		g.store(t, id, state.OwnerScope{UserID: e2eUserID, TokenID: e2eTokenID + 1}, g.holderID)
		before := g.ledger(t)
		foreign, call := g.continueOverHTTP(t, id, false)
		require.Empty(t, call.Path, "no provider sees the request")
		require.Equal(t, http.StatusNotFound, foreign.Code, foreign.Body)
		require.Equal(t, unknown.Code, foreign.Code)
		g.requireNothingCharged(t, foreign, before)
	})
}

// slowResponseStore takes a moment to write a response.
type slowResponseStore struct{ state.ResponseStateStore }

// CreateResponse stores record after a delay that no event of a socket needs.
func (s slowResponseStore) CreateResponse(ctx context.Context, record *state.ResponseStateRecord, key string) (*state.ResponseStateRecord, error) {
	time.Sleep(100 * time.Millisecond)
	return s.ResponseStateStore.CreateResponse(ctx, record, key)
}

// TestE2EResponsesWebSocketStoresEachTurn proves that a finished turn can be continued on
// another connection as soon as the caller has its last event, while the connection that
// created it is still open. A caller that reconnects at once would otherwise lose it.
func TestE2EResponsesWebSocketStoresEachTurn(t *testing.T) {
	g := newResponseWSContinuation(t, 939961)
	state.SetForTest(slowResponseStore{state.Store()})
	conn := g.onHolder(t)
	var first responseWSOutcome
	for turn := 1; turn <= 2; turn++ {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(responseWSCreate(`,"model":"gpt-5.6-terra"`))))
		first.read(t, conn, false)
		require.Len(t, first.Completed, turn)

		again, status, body := g.dial(t, "", "")
		require.Equal(t, http.StatusSwitchingProtocols, status, body)
		var second responseWSOutcome
		require.NoError(t, again.WriteMessage(websocket.TextMessage, []byte(responseWSCreate(`,"model":"gpt-5.6-terra","previous_response_id":"`+first.Completed[turn-1]+`"`))))
		second.read(t, again, false)
		require.Len(t, second.Completed, 1, "%+v", second)
		require.NoError(t, again.Close())
	}
	require.Equal(t, []string{"", g.holder.ids + "1", "", g.holder.ids + "2"}, g.holder.previous)
	require.NoError(t, conn.Close())
	g.settled(t)
}

// flakyResponseStore refuses the first writes of responses.
type flakyResponseStore struct {
	state.ResponseStateStore
	refuse, writes atomic.Int64
}

// CreateResponse counts the call and stores record once enough calls were refused.
func (s *flakyResponseStore) CreateResponse(ctx context.Context, record *state.ResponseStateRecord, key string) (*state.ResponseStateRecord, error) {
	if s.writes.Add(1) <= s.refuse.Load() {
		return nil, errors.Wrap(state.ErrStoreUnavailable, "the store is down")
	}
	return s.ResponseStateStore.CreateResponse(ctx, record, key)
}

// TestE2EResponsesWebSocketStoresTurnLater proves that a store which fails does not harm
// the turn: the caller has the answer and pays for it, and the response is stored, with
// what was asked, when the session ends.
func TestE2EResponsesWebSocketStoresTurnLater(t *testing.T) {
	g := newResponseWSContinuation(t, 939971)
	flaky := &flakyResponseStore{ResponseStateStore: state.Store()}
	flaky.refuse.Store(1)
	state.SetForTest(flaky)
	before := g.ledger(t)
	outcome := g.converse(t, g.onHolder(t), false, responseWSCreate(`,"model":"gpt-5.6-terra"`))
	require.Len(t, outcome.Completed, 1, "%+v", outcome)
	g.requireSettled(t, g.lastRequest(t), before, responseWSTerraTurn, false)
	require.EqualValues(t, 2, flaky.writes.Load(), "the stored response is written once")
	record, err := flaky.GetResponse(context.Background(), responseWSWallet, outcome.Completed[0])
	require.NoError(t, err)
	require.Len(t, record.InputItems, 1)
	require.Len(t, record.OutputItems, 1)
}
