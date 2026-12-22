package router

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/state"
)

// responseWSContinuation is a gateway with two channels that serve the same model. The
// one with the lower priority holds the stored responses.
type responseWSContinuation struct {
	*responseWSGateway
	preferred, holder *responseWSProvider
	holderID          int
}

// newResponseWSContinuation builds the gateway with an empty state store. Parameters: t
// owns it and id is the first of two channel ids. Returns: the gateway.
func newResponseWSContinuation(t *testing.T, id int) *responseWSContinuation {
	t.Helper()
	preferred, holder := newResponseWSProvider(t, 0), newResponseWSProvider(t, 0)
	// OpenAI's ids are longer than the ids that the gateway issues.
	preferred.ids, holder.ids = "resp_"+strings.Repeat("a", 47), "resp_"+strings.Repeat("b", 47)
	g := &responseWSContinuation{preferred: preferred, holder: holder, holderID: id + 1, responseWSGateway: newResponseWSGateway(t,
		preferred.channel(id, "sk-ws-preferred", 9, "gpt-5.6-terra", ""), holder.channel(id+1, "sk-ws-holder", 1, "gpt-5.6-terra", ""))}
	state.SetForTest(state.NewMemoryStore(state.DefaultLimits()))
	t.Cleanup(func() { state.SetForTest(nil) })
	// Requests over HTTP reach the same two providers. The cleanup of the gateway
	// restores the client.
	client.HTTPClient = &http.Client{}
	return g
}

// store records a response as another request has left it. Parameters: t owns the
// assertions, id is the response id, owner the wallet it belongs to and channel the
// channel that answered it.
func (g *responseWSContinuation) store(t *testing.T, id string, owner state.OwnerScope, channel int) {
	t.Helper()
	_, err := state.Store().CreateResponse(context.Background(), &state.ResponseStateRecord{GatewayResponseID: id, Owner: owner,
		Status: state.StatusCompleted, StoreMode: true, Usage: []byte(`{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}`),
		Binding: &state.ProviderBinding{ChannelID: channel, ActualModel: "gpt-5.6-terra", UpstreamResponseID: "resp_provider"}}, "")
	require.NoError(t, err)
}

// continueFrom opens a connection and continues a response in its first event. Parameters:
// t owns the assertions, query is the query of the handshake, previous the response id and
// closed tells that the gateway ends the connection. Returns: what the caller received.
func (g *responseWSContinuation) continueFrom(t *testing.T, query, previous string, closed bool) responseWSOutcome {
	t.Helper()
	conn, status, body := g.dial(t, query, "")
	require.Equal(t, http.StatusSwitchingProtocols, status, body)
	return g.converse(t, conn, closed, responseWSCreate(`,"model":"gpt-5.6-terra","previous_response_id":"`+previous+`"`))
}

// onHolder opens a connection that reaches the holder, because the other channel is out of
// service until it is open. Parameters: t owns the assertions. Returns: the connection.
func (g *responseWSContinuation) onHolder(t *testing.T) *websocket.Conn {
	t.Helper()
	serve := func(status int, enabled bool) {
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", g.holderID-1).Update("status", status).Error)
		require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", g.holderID-1).Update("enabled", enabled).Error)
	}
	serve(model.ChannelStatusManuallyDisabled, false)
	conn, status, body := g.dial(t, "?model=gpt-5.6-terra", "")
	require.Equal(t, http.StatusSwitchingProtocols, status, body)
	serve(model.ChannelStatusEnabled, true)
	return conn
}

// disableHolder takes the channel that holds the responses out of service. Parameters: t
// owns the assertions.
func (g *responseWSContinuation) disableHolder(t *testing.T) {
	t.Helper()
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", g.holderID).Update("status", model.ChannelStatusManuallyDisabled).Error)
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", g.holderID).Update("enabled", false).Error)
}

// turns returns how many turns each provider has answered. It takes no parameters.
func (g *responseWSContinuation) turns() (preferred, holder int) {
	_, first := g.preferred.seen()
	_, second := g.holder.seen()
	return len(first), len(second)
}

// TestE2EResponsesWebSocketContinuesOnItsChannel proves that a new connection whose first
// event continues a stored response reaches the channel that holds it, whichever channel
// has the higher priority: only that provider knows the response.
func TestE2EResponsesWebSocketContinuesOnItsChannel(t *testing.T) {
	mine := state.OwnerScope{UserID: e2eUserID, TokenID: e2eTokenID}
	t.Run("after_a_reconnect", func(t *testing.T) {
		g := newResponseWSContinuation(t, 939901)
		first := g.converse(t, g.onHolder(t), false, responseWSCreate(`,"model":"gpt-5.6-terra"`))
		require.Equal(t, []string{g.holder.ids + "1"}, first.Completed)

		before := g.ledger(t)
		outcome := g.continueFrom(t, "", first.Completed[0], false)
		require.Len(t, outcome.Completed, 1, "close %d %s", outcome.Close, outcome.Reason)
		require.Equal(t, []string{"", first.Completed[0]}, g.holder.previous)
		handshakes, _ := g.preferred.seen()
		require.Empty(t, handshakes)
		row := g.requireSettled(t, g.lastRequest(t), before, responseWSTerraTurn, false)
		require.Equal(t, g.holderID, row.ChannelId)

		conn, _, _ := g.dial(t, "", "")
		require.Len(t, g.converse(t, conn, false, responseWSCreate(`,"model":"gpt-5.6-terra"`)).Completed, 1)
		require.Len(t, g.preferred.previous, 1, "a turn that continues nothing takes the usual channel")
	})
	t.Run("stored_over_http", func(t *testing.T) {
		g := newResponseWSContinuation(t, 939903)
		id, err := state.NewResponseID()
		require.NoError(t, err)
		g.store(t, id, mine, g.holderID)
		before := g.ledger(t)
		outcome := g.continueFrom(t, "", id, false)
		require.Len(t, outcome.Completed, 1, "%+v", outcome)
		require.Equal(t, []string{"resp_provider"}, g.holder.previous, "the provider gets its own id")
		g.requireSettled(t, g.lastRequest(t), before, responseWSTerraTurn, false)
	})
}

// TestE2EResponsesWebSocketRefusesForeignResponse proves that a response of another user
// or of another key of the same user is as unknown as an id that never existed: the same
// channel is connected, even when the one that holds the response is disabled, and the
// caller reads the same words. No provider sees the turn and nothing is charged. The
// answer is OpenAI's own event for an unknown response, and as there the connection
// stays open, so that the caller can send the turn again with its whole input.
func TestE2EResponsesWebSocketRefusesForeignResponse(t *testing.T) {
	for index, tc := range []struct {
		name  string
		owner state.OwnerScope
		// disabled takes the holder out of service after the response was stored.
		disabled bool
		query    string
	}{
		{name: "never_existed"},
		{name: "of_another_user", owner: state.OwnerScope{UserID: e2eUserID + 1, TokenID: e2eTokenID + 1}},
		{name: "of_another_key", owner: state.OwnerScope{UserID: e2eUserID, TokenID: e2eTokenID + 1}},
		{name: "of_another_user_on_a_disabled_channel", owner: state.OwnerScope{UserID: e2eUserID + 1, TokenID: e2eTokenID + 1}, disabled: true},
		// The handshake has chosen the channel before the event arrives.
		{name: "with_the_model_in_the_query", owner: state.OwnerScope{UserID: e2eUserID, TokenID: e2eTokenID}, query: "?model=gpt-5.6-terra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newResponseWSContinuation(t, 939911+2*index)
			id := g.holder.ids + "7"
			if tc.owner.Valid() {
				g.store(t, id, tc.owner, g.holderID)
			}
			if tc.disabled {
				g.disableHolder(t)
			}
			refused := responseWSOutcome{Status: http.StatusBadRequest, Code: "previous_response_not_found",
				Message: "Previous response with id '" + id + "' not found."}
			before := g.ledger(t)
			require.Equal(t, refused, g.continueFrom(t, tc.query, id, false))
			handshakes, _ := g.preferred.seen()
			require.Len(t, handshakes, 1, "the usual channel is connected")
			handshakes, _ = g.holder.seen()
			require.Empty(t, handshakes, "nothing tells the caller where the response is")
			preferred, holder := g.turns()
			require.Zero(t, preferred+holder)
			g.requireNothingCharged(t, g.lastRequest(t), before)

			conn, status, body := g.dial(t, tc.query, "")
			require.Equal(t, http.StatusSwitchingProtocols, status, body)
			outcome := g.converse(t, conn, false, responseWSCreate(`,"model":"gpt-5.6-terra","previous_response_id":"`+id+`"`),
				responseWSCreate(`,"model":"gpt-5.6-terra"`), responseWSCreate(`,"model":"gpt-5.6-terra","previous_response_id":"`+id+`"`))
			refused.Completed = []string{g.preferred.ids + "1"}
			require.Equal(t, refused, outcome, "the turn between the refused ones is answered")
			g.requireSettled(t, g.lastRequest(t), before, responseWSTerraTurn, false)
		})
	}
}

// TestE2EResponsesWebSocketHolderUnavailable proves that no other channel is tried when
// the one that holds the caller's response cannot be connected or is out of service.
// Another one could only refuse the turn, as if the response were lost.
func TestE2EResponsesWebSocketHolderUnavailable(t *testing.T) {
	mine := state.OwnerScope{UserID: e2eUserID, TokenID: e2eTokenID}
	unavailable := func(t *testing.T, g *responseWSContinuation, before e2eLedger) {
		t.Helper()
		outcome := g.continueFrom(t, "", "resp_mine", true)
		require.Equal(t, "model_not_available", outcome.Code, outcome.Reason)
		require.Equal(t, http.StatusServiceUnavailable, outcome.Status)
		require.Equal(t, websocket.CloseTryAgainLater, outcome.Close)
		require.Contains(t, outcome.Message, "holds the previous response")
		require.Equal(t, before, g.ledger(t))
		handshakes, _ := g.preferred.seen()
		require.Empty(t, handshakes)
	}
	t.Run("unreachable", func(t *testing.T) {
		g := newResponseWSContinuation(t, 939931)
		g.holder.refuse = http.StatusServiceUnavailable
		g.store(t, "resp_mine", mine, g.holderID)
		before := g.ledger(t)
		outcome := g.continueFrom(t, "", "resp_mine", true)
		require.Equal(t, "upstream_connect_failed", outcome.Code, outcome.Reason)
		require.Equal(t, http.StatusBadGateway, outcome.Status)
		require.Equal(t, websocket.CloseTryAgainLater, outcome.Close)
		g.requireNothingCharged(t, g.lastRequest(t), before)
		// The failure has put the channel into its cooldown.
		unavailable(t, g, before)
		handshakes, _ := g.holder.seen()
		require.Len(t, handshakes, 1)
	})
	t.Run("disabled", func(t *testing.T) {
		g := newResponseWSContinuation(t, 939933)
		g.store(t, "resp_mine", mine, g.holderID)
		g.disableHolder(t)
		unavailable(t, g, g.ledger(t))
		handshakes, _ := g.holder.seen()
		require.Empty(t, handshakes)
	})
}

// TestE2EResponsesWebSocketSubprotocol proves that a browser, which can pass its key only
// as a subprotocol, gets a connection that names another protocol it has offered and never
// the one with the key. Browsers refuse a connection that names none of their protocols.
func TestE2EResponsesWebSocketSubprotocol(t *testing.T) {
	provider := newResponseWSProvider(t, 0)
	g := newResponseWSGateway(t, provider.channel(939941, "sk-ws", 1, "gpt-5.6-terra", ""))
	secret := "openai-insecure-api-key.sk-" + g.key
	for name, tc := range map[string]struct {
		offered []string
		// header passes the key in the Authorization header as well.
		header bool
		want   string
	}{
		"key_last":        {offered: []string{"realtime", secret}, want: "realtime"},
		"key_first":       {offered: []string{secret, "realtime"}, want: "realtime"},
		"only_the_key":    {offered: []string{secret}},
		"key_in_a_header": {offered: []string{secret, "realtime"}, header: true, want: "realtime"},
		"none":            {header: true},
	} {
		for transport, query := range map[string]string{"first_event": "", "query": "?model=gpt-5.6-terra"} {
			t.Run(name+"/"+transport, func(t *testing.T) {
				header := http.Header{}
				if tc.header {
					header.Set("Authorization", "Bearer sk-"+g.key)
				}
				before := g.ledger(t)
				dialer := websocket.Dialer{Subprotocols: tc.offered}
				conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(g.server.URL, "http")+"/v1/responses"+query, header)
				require.NoError(t, err)
				defer response.Body.Close()
				defer conn.Close()
				require.Equal(t, tc.want, conn.Subprotocol())
				for field, values := range response.Header {
					require.NotContains(t, strings.Join(values, " "), g.key, field)
				}
				outcome := g.converse(t, conn, false, responseWSCreate(`,"model":"gpt-5.6-terra"`))
				require.Len(t, outcome.Completed, 1)
				g.requireSettled(t, g.lastRequest(t), before, responseWSTerraTurn, false)
			})
		}
	}
	require.Len(t, provider.protocols, 10)
	for _, offered := range provider.protocols {
		require.NotContains(t, offered, g.key, "the provider never sees the caller's key")
	}
}
