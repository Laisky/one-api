package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/state"
)

// TestResponseWSStoreKeepsResponse verifies a store=true response observed on
// a native Responses websocket is committed under its upstream id and is
// retrievable afterwards, idempotently (proposal ST-011, rows WS04/S05).
func TestResponseWSStoreKeepsResponse(t *testing.T) {
	store := enableStateForTest(t)
	c, _ := newBridgeTestContext(t)

	meta := testMeta()
	meta.ActualModelName = "gpt-5"

	resp := &openai.ResponseAPIResponse{
		Id:     "resp_upstream_abc",
		Model:  "gpt-5",
		Status: "completed",
		Output: []openai.OutputItem{{
			Type:    "message",
			Role:    "assistant",
			Status:  "completed",
			Content: []openai.OutputContent{{Type: "output_text", Text: "hello ws"}},
		}},
		Usage: &openai.ResponseAPIUsage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5},
	}

	newResponseWSStore(c, meta).keep(resp)

	rec, err := store.GetResponse(context.Background(), testOwner(), "resp_upstream_abc")
	require.NoError(t, err)
	require.NotNil(t, rec.Binding)
	require.Equal(t, "resp_upstream_abc", rec.Binding.UpstreamResponseID)
	require.Equal(t, meta.ChannelId, rec.Binding.ChannelID)
	require.Len(t, rec.OutputItems, 1)
	require.True(t, rec.StoreMode)
	require.Equal(t, state.StatusCompleted, rec.Status)
	createdAt := rec.CreatedAt

	// Idempotent: a re-observed response does not create a second/altered node.
	newResponseWSStore(c, meta).keep(resp)
	rec2, err := store.GetResponse(context.Background(), testOwner(), "resp_upstream_abc")
	require.NoError(t, err)
	require.Equal(t, createdAt, rec2.CreatedAt)
}

// TestResponseWSStoreDisabledIsNoOp verifies nothing is stored
// when the feature is disabled (row O01).
func TestResponseWSStoreDisabledIsNoOp(t *testing.T) {
	require.False(t, state.Enabled())
	c, _ := newBridgeTestContext(t)
	meta := testMeta()
	// Must not panic and must not attempt any store access.
	stored := newResponseWSStore(c, meta)
	require.Nil(t, stored)
	stored.admit([]byte(`{}`))
	stored.answered(openai.ResponseAPIWSTurnOutcome{Turn: 1, ResponseID: "resp_x"})
	stored.keep(&openai.ResponseAPIResponse{Id: "resp_x"})
	stored.finish()
}

// answerWSTurn reports a finished turn as the proxy does. Parameters: stored is the store of
// the session, turn the number of the turn and id the response, which answers "answer".
func answerWSTurn(stored *responseWSStore, turn int64, id string) {
	stored.answered(openai.ResponseAPIWSTurnOutcome{Turn: turn, ResponseID: id, Receipt: &relaymodel.UsageReceipt{}})
	stored.keep(&openai.ResponseAPIResponse{Id: id, Model: "gpt-5", Status: "completed", Output: []openai.OutputItem{{Type: "message",
		Role: "assistant", Content: []openai.OutputContent{{Type: "output_text", Text: "answer"}}}}})
}

// TestResponseWSStoreKeepsRequests proves that a stored response has the input,
// instructions and parent of its own turn, whatever became of the other turns, and that
// nothing of a turn is held once it is stored.
func TestResponseWSStoreKeepsRequests(t *testing.T) {
	store := enableStateForTest(t)
	c, _ := newBridgeTestContext(t)
	stored := newResponseWSStore(c, testMeta())
	for _, frame := range []string{
		`{"type":"response.create","input":"one","instructions":"be brief"}`,
		`{"type":"response.create","input":"refused"}`,
		`{"type":"response.create","input":"private","store":false}`,
		`{"type":"response.create","input":[{"role":"user","content":"two"},{"role":"user","content":"three"}],"previous_response_id":" resp_1 "}`,
	} {
		stored.admit([]byte(frame))
	}
	answerWSTurn(stored, 1, "resp_1")
	stored.answered(openai.ResponseAPIWSTurnOutcome{Turn: 2})
	answerWSTurn(stored, 3, "resp_3")
	answerWSTurn(stored, 4, "resp_4")
	stored.keep(&openai.ResponseAPIResponse{Id: "resp_running", Status: "in_progress"})
	stored.finish()
	require.Zero(t, stored.held)
	require.Empty(t, stored.requests)

	first, err := store.GetResponse(context.Background(), testOwner(), "resp_1")
	require.NoError(t, err)
	require.Len(t, first.InputItems, 1)
	require.JSONEq(t, `{"type":"message","role":"user","content":"one"}`, string(first.InputItems[0].Raw))
	require.Equal(t, "be brief", *first.Instructions)
	require.Empty(t, first.ParentResponseID)
	for _, id := range []string{"resp_3", "resp_running"} {
		_, err = store.GetResponse(context.Background(), testOwner(), id)
		require.ErrorIs(t, err, state.ErrNotFound, id)
	}
	last, err := store.GetResponse(context.Background(), testOwner(), "resp_4")
	require.NoError(t, err)
	require.Len(t, last.InputItems, 2)
	require.Equal(t, "resp_1", last.ParentResponseID)
}

// TestResponseWSStoreWithoutRequest proves that a turn whose request is too large to be
// held or stored can still be continued on its own channel, and that no other channel
// continues it as if the caller had asked nothing.
func TestResponseWSStoreWithoutRequest(t *testing.T) {
	for name, limits := range map[string]struct{ held, items int }{"held": {held: 50, items: 9}, "stored": {held: 4096, items: 2}} {
		t.Run(name, func(t *testing.T) {
			enableStateForTest(t)
			store := state.NewMemoryStore(state.Limits{MaxItemCount: limits.items})
			state.SetForTest(store)
			c, _ := newBridgeTestContext(t)
			stored := newResponseWSStore(c, testMeta())
			stored.limit = limits.held
			stored.admit([]byte(`{"type":"response.create","input":["one","two","three"]}`))
			stored.admit([]byte(`{"type":"response.create","input":"four"}`))
			answerWSTurn(stored, 1, "resp_large")
			answerWSTurn(stored, 2, "resp_small")
			require.Zero(t, stored.held)
			require.Empty(t, stored.unstored)

			record, err := store.GetResponse(context.Background(), testOwner(), "resp_large")
			require.NoError(t, err)
			require.Equal(t, "resp_large", record.Binding.UpstreamResponseID)
			require.Empty(t, record.InputItems)
			require.Len(t, record.OutputItems, 1)
			items, refusal := hydratePreviousResponseChain(context.Background(), store, testOwner(), state.DefaultLimits(), "resp_small", testMeta())
			require.Nil(t, refusal)
			require.Len(t, items, 2)
			_, refusal = hydratePreviousResponseChain(context.Background(), store, testOwner(), state.DefaultLimits(), "resp_large", testMeta())
			require.NotNil(t, refusal)
			require.Equal(t, codeStateNotPortable, refusal.Code)
			require.Equal(t, http.StatusConflict, refusal.StatusCode)
		})
	}
}

// failingResponseStore takes no response while it fails. A hanging one answers only when
// the caller gives up.
type failingResponseStore struct {
	state.ResponseStateStore
	failing, hanging bool
	order            []string
}

// CreateResponse stores record unless the store fails.
func (s *failingResponseStore) CreateResponse(ctx context.Context, record *state.ResponseStateRecord, key string) (*state.ResponseStateRecord, error) {
	if s.hanging {
		<-ctx.Done()
		return nil, errors.Wrap(state.ErrStoreUnavailable, ctx.Err().Error())
	}
	if s.failing {
		return nil, errors.WithStack(state.ErrStoreUnavailable)
	}
	s.order = append(s.order, record.GatewayResponseID)
	return s.ResponseStateStore.CreateResponse(ctx, record, key)
}

// TestResponseWSStoreRecovers proves that a store which fails or hangs costs a turn only a
// short wait, and that its response is stored, with its request, as soon as the store
// works again: with a later turn or when the session ends.
func TestResponseWSStoreRecovers(t *testing.T) {
	store := &failingResponseStore{ResponseStateStore: enableStateForTest(t), hanging: true}
	state.SetForTest(store)
	c, _ := newBridgeTestContext(t)
	stored := newResponseWSStore(c, testMeta())
	for range 4 {
		stored.admit([]byte(`{"type":"response.create","input":"question"}`))
	}
	begin := time.Now()
	answerWSTurn(stored, 1, "resp_1")
	require.Less(t, time.Since(begin), responseWSStoreTurnLimit+time.Second)
	store.hanging, store.failing = false, true
	answerWSTurn(stored, 2, "resp_2")
	require.Empty(t, store.order)
	require.Positive(t, stored.held)
	store.failing = false
	answerWSTurn(stored, 3, "resp_3")
	require.Equal(t, []string{"resp_3", "resp_2", "resp_1"}, store.order, "the response a caller continues next comes first")
	store.failing = true
	answerWSTurn(stored, 4, "resp_4")
	store.failing = false
	stored.finish()
	stored.finish()
	require.Equal(t, []string{"resp_3", "resp_2", "resp_1", "resp_4"}, store.order)
	require.Zero(t, stored.held)
	for _, id := range store.order {
		record, err := store.GetResponse(context.Background(), testOwner(), id)
		require.NoError(t, err)
		require.Len(t, record.InputItems, 1, id)
	}
}
