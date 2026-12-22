package controller

import (
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGeminiLiveContextUpdateDeclaresTools replaces the tools of a running session. The new
// tools are charged like those of the setup, and also when the turn that may have used
// them has no receipt.
func TestGeminiLiveContextUpdateDeclaresTools(t *testing.T) {
	const setup = `{"setup":{"model":"` + liveBudgetModel + `","tools":[{"functionDeclarations":[{"name":"f"}]}]}}`
	const update = `{"context_update":{"tools":{"tools":[{"google_search":{}},{"functionDeclarations":[{"name":"g"}]}]}}}`
	paid := runLiveToolSession(t, liveBudgetOptions{}, setup, map[int][][]byte{
		2: {liveSays, liveGrounding("a"), liveReceiptFrame(1000, 0, 0, 100, 0, 0)},
	}, 2, update, liveTextInput("go"))
	require.JSONEq(t, `{"contextUpdate":{"tools":{"tools":[{"googleSearch":{}},{"functionDeclarations":[{"name":"g"}]}]}}}`, paid.frames[0].JSON)
	require.EqualValues(t, 600+2*liveQueryQuota, paid.charge)
	require.Equal(t, map[string]int64{"web_search": 2}, paid.toolRows)
	require.GreaterOrEqual(t, paid.frames[1].UserDebit, int64(5*liveQueryQuota), "five queries are funded before the turn")

	lost := runLiveToolSession(t, liveBudgetOptions{}, setup, map[int][][]byte{2: {liveSays}}, 2, update, liveTextInput("go"))
	require.Equal(t, map[string]int64{"web_search": 1}, lost.toolRows)
	require.Greater(t, lost.charge, int64(liveQueryQuota))

	refused := runLiveToolSession(t, liveBudgetOptions{Tooling: &model.ChannelToolingConfig{Whitelist: []string{"code_execution"}}},
		setup, nil, 0, update)
	require.Equal(t, "gemini_live_invalid_client_frame: contextUpdate.tools.tools[0].googleSearch is not allowed on this channel", refused.reason)
	require.Empty(t, refused.frames, "the update did not reach the provider")
	require.Zero(t, refused.charge)
}

// TestGeminiLiveFunctionResponseStream sends the result of one call in parts, with every
// documented field. All parts reach the provider, and the receipts of the two turns are
// the whole charge.
func TestGeminiLiveFunctionResponseStream(t *testing.T) {
	const setup = `{"setup":{"model":"` + liveBudgetModel + `","tools":[{"functionDeclarations":[{"name":"f","behavior":"NON_BLOCKING"}]}]}}`
	part := func(fields string) string {
		return `{"toolResponse":{"functionResponses":[{"id":"1","name":"f","response":{"output":"x"},` + fields + `}]}}`
	}
	first, last := part(`"willContinue":true,"scheduling":"SILENT"`), part(`"willContinue":false,"scheduling":"WHEN_IDLE"`)
	session := runLiveToolSession(t, liveBudgetOptions{}, setup, map[int][][]byte{
		1: {[]byte(`{"toolCall":{"functionCalls":[{"id":"1","name":"f","args":{}}]}}`)},
		2: {liveSays},
		3: {liveReceiptFrame(1000, 0, 0, 100, 0, 0)},
		4: {liveSays, liveReceiptFrame(2000, 0, 0, 100, 0, 0)},
	}, 4, liveTextInput("go"), first, last, liveTextInput("and"))
	require.Len(t, session.frames, 4)
	require.JSONEq(t, first, session.frames[1].JSON)
	require.JSONEq(t, last, session.frames[2].JSON)
	require.EqualValues(t, 600+975, session.charge)

	finished := runLiveToolSession(t, liveBudgetOptions{}, setup, map[int][][]byte{
		1: {[]byte(`{"toolCall":{"functionCalls":[{"id":"1","name":"f","args":{}}]}}`)},
	}, 0, liveTextInput("go"), last, first)
	require.Contains(t, finished.reason, "gemini_live_unrequested_tool_response")
	require.Len(t, finished.frames, 2)
}

// TestGeminiLiveUnknownClientFieldIsNamed stops a frame with a field that Google does not
// document before it is forwarded.
func TestGeminiLiveUnknownClientFieldIsNamed(t *testing.T) {
	session := runLiveToolSession(t, liveBudgetOptions{}, `{"setup":{"model":"`+liveBudgetModel+`"}}`, nil, 0,
		`{"realtimeInput":{"text":"x","serviceTier":"priority"}}`)
	require.Equal(t, "gemini_live_invalid_client_frame: realtimeInput.serviceTier is not a documented Live field", session.reason)
	require.Empty(t, session.frames)
	require.Zero(t, session.charge)
}

// TestGeminiLiveAvatarNeedsAVideoPrice refuses an avatar where Google publishes no price for
// generated video, such as on the Developer API, before the setup is forwarded.
func TestGeminiLiveAvatarNeedsAVideoPrice(t *testing.T) {
	env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: 1_000_000, TokenQuota: 1_000_000, Group: 1}, newLiveRecorder(1_000_000, 1_000_000, nil).serve)
	conn, _, err := websocket.DefaultDialer.Dial(env.gateway, nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(liveAvatarSetup)))
	require.Equal(t, "gemini_live_unpriceable_input", awaitClose(conn, 5*time.Second))
	env.finish()
	require.Zero(t, env.setups.Load())
}
