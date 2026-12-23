package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rmeta "github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/state"
)

// TestResponseAPIWSOwnership checks real socket dispatch for owner bindings and rejects alternate-path background work.
// A turn that continues a response which the caller does not have here is answered with OpenAI's event, and the
// connection stays usable.
func TestResponseAPIWSOwnership(t *testing.T) {
	for _, scenario := range []string{"initial", "owner", "foreign", "unknown", "disabled", "other-channel", "store-failure", "background", "binary-foreign"} {
		t.Run(scenario, func(t *testing.T) {
			store := state.NewMemoryStore(state.DefaultLimits())
			state.SetForTest(store)
			t.Cleanup(func() { state.SetForTest(nil) })
			_, err := store.CreateResponse(context.Background(), &state.ResponseStateRecord{GatewayResponseID: "resp_gateway", Owner: state.OwnerScope{UserID: 1, TokenID: 2}, StoreMode: true, Status: state.StatusCompleted, Binding: &state.ProviderBinding{ChannelID: 3, APIType: 0, UpstreamResponseID: "resp_bound_provider"}}, "")
			require.NoError(t, err)
			if scenario == "disabled" {
				state.SetForTest(nil)
			}
			if scenario == "store-failure" {
				state.SetForTest(unreadableResponseStore{store})
			}
			received := make(chan string, 4)
			upstream := newOwnershipUpstream(t, received)
			defer upstream.Close()
			done := make(chan *rmodel.ErrorWithStatusCode, 1)
			router := gin.New()
			router.GET("/v1/responses", func(c *gin.Context) {
				meta := &rmeta.Meta{Mode: relaymode.ResponseAPI, BaseURL: upstream.URL, APIKey: "fixture", ActualModelName: "gpt-4o-mini", UserId: 1, TokenId: 2, ChannelId: 3}
				if scenario == "foreign" || scenario == "binary-foreign" {
					meta.UserId = 9
				}
				if scenario == "other-channel" {
					meta.ChannelId = 4
				}
				bizErr, _, _ := ResponseAPIWebSocketHandlerWithAdmission(c, meta, nil)
				done <- bizErr
			})
			proxy := httptest.NewServer(router)
			defer proxy.Close()
			conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxy.URL, "http")+"/v1/responses", nil)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			defer func() { require.NoError(t, conn.Close()) }()
			payload := `{"type":"response.create","model":"gpt-4o-mini","stream_id":"main","previous_response_id":"resp_gateway","input":"continue"}`
			if scenario == "initial" {
				payload = `{"type":"response.create","model":"gpt-4o-mini","input":"hello"}`
			}
			if scenario == "unknown" {
				payload = strings.ReplaceAll(payload, "resp_gateway", "resp_unknown")
			}
			if scenario == "background" {
				payload = `{"type":"response.create","model":"gpt-4o-mini","background":true,"input":"hello"}`
			}
			frameType := websocket.TextMessage
			if scenario == "binary-foreign" {
				frameType = websocket.BinaryMessage
			}
			require.NoError(t, conn.WriteMessage(frameType, []byte(payload)))
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
			_, answer, readErr := conn.ReadMessage()
			refused := scenario != "owner" && scenario != "initial" && scenario != "background"
			if refused {
				require.NoError(t, readErr, "only the turn is refused")
				id := "resp_gateway"
				if scenario == "unknown" {
					id = "resp_unknown"
				}
				event := `{"type":"error","status":400,"stream_id":"main","error":{"type":"invalid_request_error","code":"previous_response_not_found",` +
					`"message":"Previous response with id '` + id + `' not found.","param":"previous_response_id"}}`
				if scenario == "store-failure" {
					event = `{"type":"error","status":503,"stream_id":"main","error":{"type":"server_error","code":"state_store_unavailable","param":"previous_response_id",` +
						`"message":"The previous response could not be looked up. Send the turn again, or send the whole input without previous_response_id."}}`
				}
				require.JSONEq(t, event, string(answer))
				require.Empty(t, received, "rejected frame reached the provider")
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"the whole input"}`)))
				_, answer, readErr = conn.ReadMessage()
				require.NoError(t, readErr)
				require.Contains(t, string(answer), "response.completed")
				require.Contains(t, <-received, "the whole input")
			} else if scenario == "owner" || scenario == "initial" {
				require.NoError(t, readErr)
				select {
				case forwarded := <-received:
					if scenario == "owner" {
						require.Contains(t, forwarded, "resp_bound_provider")
					}
				case <-time.After(time.Second):
					t.Fatal("valid request was not forwarded")
				}
			} else {
				require.Error(t, readErr, "unauthorized frame must close the socket before forwarding")
				require.Empty(t, received, "rejected frame reached the provider")
			}
			if scenario == "initial" {
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","previous_response_id":"resp_session","input":"continue locally"}`)))
				_, _, err := conn.ReadMessage()
				require.NoError(t, err, "provider-confirmed store=false responses remain usable on this socket")
				select {
				case forwarded := <-received:
					require.Contains(t, forwarded, "resp_session")
				case <-time.After(time.Second):
					t.Fatal("same-socket continuation was not forwarded")
				}
			}

			if readErr == nil {
				require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second)))
			}
			select {
			case bizErr := <-done:
				if scenario != "background" {
					require.Nil(t, bizErr)
				} else {
					require.NotNil(t, bizErr, "rejection before execution must release the handshake reservation")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("proxy did not terminate")
			}
		})
	}
}

// unreadableResponseStore is a store whose response lookups fail.
type unreadableResponseStore struct{ state.ResponseStateStore }

// GetResponseBinding always fails. Its parameters are ignored.
func (unreadableResponseStore) GetResponseBinding(context.Context, state.OwnerScope, string) (*state.ProviderBinding, error) {
	return nil, errors.New("connection to the store lost")
}

// newOwnershipUpstream records every application frame, including binary frames, and returns a terminal fixture response.
func newOwnershipUpstream(t *testing.T, received chan<- string) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade fixture socket: %v", err)
			return
		}
		defer func() {
			if err := conn.Close(); err != nil {
				t.Errorf("close fixture socket: %v", err)
			}
		}()
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			} // Closing either proxy leg terminates the fixture.
			received <- string(payload)
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_session","store":false,"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)); err != nil {
				t.Errorf("write fixture completion: %v", err)
				return
			}
		}
	}))
}
