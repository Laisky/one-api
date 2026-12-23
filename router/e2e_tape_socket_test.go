package router

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// socketBase ends the base URL of a local OpenAI; the gateway knows OpenAI by its host name.
const socketBase = "/api.openai.com"

// socketTape is a recorded session of a provider's WebSocket API, see tape.
type socketTape struct {
	Recorded string `json:"recorded"`
	// URL is what the gateway dialled.
	URL    string        `json:"url"`
	Frames []socketFrame `json:"frames"`
	// Client are the frames that the client received, ids masked.
	Client []string `json:"client"`
}

// socketFrame is one text frame between the gateway and the provider. Exactly one member
// is set.
type socketFrame struct {
	Gateway  string `json:"gateway,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// socketCase is a client session with a provider.
type socketCase struct {
	provider string
	kind     int
	// host is the provider's own; the gateway of the test dials a local relay instead.
	host   string
	config map[string]any
	model  string
	path   string
	// play is the client: it sends frames and waits for the provider's.
	play func(c *socketClient)
	// cost adds up the provider's receipts in USD at the published prices.
	cost func(frames []map[string]any) float64
}

// socketClient is the client's end of a session.
type socketClient struct {
	t    *testing.T
	conn *websocket.Conn
	got  []string
}

// send writes one event. Parameters: event is JSON text.
func (c *socketClient) send(event string) {
	c.t.Helper()
	require.NoError(c.t, c.conn.WriteMessage(websocket.TextMessage, []byte(event)))
}

// until reads up to the first frame that contains text and returns it. Parameters: text is
// part of the awaited frame.
func (c *socketClient) until(text string) map[string]any {
	c.t.Helper()
	for {
		_, raw, err := c.conn.ReadMessage()
		require.NoError(c.t, err, "waiting for %s after %v", text, c.got)
		c.got = append(c.got, tapeMask(socketSilence(string(raw))))
		if strings.Contains(string(raw), text) {
			var event map[string]any
			require.NoError(c.t, json.Unmarshal(raw, &event))
			return event
		}
	}
}

// socketAudio matches long base64 data and socketQuiet what socketSilence makes of it.
var (
	socketAudio = regexp.MustCompile(`"[A-Za-z0-9+/]{400,}={0,2}"`)
	socketQuiet = regexp.MustCompile(`"silence:[0-9]+"`)
)

// socketSilence replaces audio by its length, because the sound does not matter and would
// make a tape large. Parameters: frame is JSON text.
func socketSilence(frame string) string {
	return socketAudio.ReplaceAllStringFunc(frame, func(data string) string {
		return fmt.Sprintf(`"silence:%d"`, base64.StdEncoding.DecodedLen(len(data)-2)-strings.Count(data, "="))
	})
}

// socketSound is the reverse of socketSilence: it returns silent audio of that length.
// Parameters: frame is JSON text of a tape.
func socketSound(frame string) string {
	return socketQuiet.ReplaceAllStringFunc(frame, func(mark string) string {
		var length int
		_, _ = fmt.Sscanf(mark, `"silence:%d"`, &length)
		return `"` + silence(length) + `"`
	})
}

// socketCases returns the sessions by name. It takes no parameters.
func socketCases() map[string]socketCase {
	const openai = "https://api.openai.com"
	return map[string]socketCase{
		"openai_responses": {provider: "openai", kind: channeltype.OpenAI, host: openai, model: "gpt-5.4-nano", path: "/v1/responses?model=gpt-5.4-nano",
			play: func(c *socketClient) {
				c.send(`{"type":"response.create","model":"gpt-5.4-nano","input":"Remember the word cat. Reply with exactly: Hi","max_output_tokens":400}`)
				first, _ := c.until(`"type":"response.completed"`)["response"].(map[string]any)
				c.send(fmt.Sprintf(`{"type":"response.create","model":"gpt-5.4-nano","previous_response_id":%q,"input":"Which word? Reply with it only.","max_output_tokens":400}`, first["id"]))
				require.Contains(c.t, fmt.Sprint(c.until(`"type":"response.completed"`)), "cat")
			},
			cost: func(frames []map[string]any) float64 {
				return socketTokens(frames, "response.completed", "response", tapePrice{in: 0.2, cached: 0.02, out: 1.25})
			}},
		"openai_realtime": {provider: "openai", kind: channeltype.OpenAI, host: openai, model: "gpt-realtime-mini", path: "/v1/realtime?model=gpt-realtime-mini",
			play: func(c *socketClient) {
				c.until(`"type":"session.created"`)
				c.send(`{"type":"session.update","session":{"type":"realtime","output_modalities":["text"]}}`)
				c.until(`"type":"session.updated"`)
				c.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply with exactly: Hi"}]}}`)
				c.send(`{"type":"response.create"}`)
				require.Contains(c.t, fmt.Sprint(c.until(`"type":"response.done"`)), "Hi")
			},
			cost: func(frames []map[string]any) float64 {
				return socketTokens(frames, "response.done", "response", tapePrice{in: 0.6, cached: 0.06, out: 2.4})
			}},
		"openai_live": {provider: "openai", kind: channeltype.OpenAI, host: openai, model: "gpt-live-1", path: "/v1/live/sessions",
			play: func(c *socketClient) {
				c.send(`{"type":"session.start","session":{"model":"gpt-live-1"}}`)
				c.until(`"type":"session.started"`)
				c.send(`{"type":"session.input_audio.append","audio":"` + silence(pcmBytes(1)) + `"}`)
				c.until(`"type":"session.usage.updated"`)
				c.send(`{"type":"session.close"}`)
				c.until(`"type":"session.closed"`)
			},
			cost: func(frames []map[string]any) float64 {
				usage, _ := frames[len(frames)-1]["usage"].(map[string]any)
				seconds, _ := usage["seconds"].(float64)
				paused, _ := usage["paused_seconds"].(float64)
				return ((seconds-paused)*0.05 + paused*0.02) / 60
			}},
		"vertexai_live": {provider: "vertexai", kind: channeltype.VertextAI, host: "https://us-central1-aiplatform.googleapis.com",
			config: map[string]any{"region": "us-central1", "vertex_ai_project_id": "tape-project", "vertex_ai_adc": "tape-adc"},
			model:  "gemini-3.8-live", path: "/v1/realtime?model=gemini-3.8-live",
			play: func(c *socketClient) {
				c.send(`{"setup":{"model":"gemini-3.8-live","generationConfig":{"responseModalities":["AUDIO"]}}}`)
				c.until(`"setupComplete"`)
				c.send(`{"clientContent":{"turnComplete":true,"turns":[{"role":"user","parts":[{"text":"Say exactly: Hi"}]}]}}`)
				c.until(`"turnComplete"`)
			},
			// Vertex AI reports a turn once, with its last frame.
			cost: func(frames []map[string]any) (usd float64) {
				usage, _ := frames[len(frames)-1]["usageMetadata"].(map[string]any)
				for side, prices := range map[string]map[any]float64{"promptTokensDetails": {"TEXT": 0.75}, "candidatesTokensDetails": {"AUDIO": 12, "TEXT": 4.5}} {
					for _, part := range tapeList(usage[side]) {
						count, _ := part["tokenCount"].(float64)
						usd += count * prices[part["modality"]] / 1e6
					}
				}
				thoughts, _ := usage["thoughtsTokenCount"].(float64)
				return usd + thoughts*4.5/1e6
			}},
	}
}

// socketTokens adds up the token receipts of a session. Parameters: frames are the
// provider's, event is the type of those that end a response, member holds the response
// and price is what its text costs. Returns: USD.
func socketTokens(frames []map[string]any, event, member string, price tapePrice) (usd float64) {
	for _, frame := range frames {
		response, _ := frame[member].(map[string]any)
		if frame["type"] != event || response == nil {
			continue
		}
		raw, _ := json.Marshal(map[string]any{"usage": response["usage"]})
		usd += (&tapeRun{}).receipt(&tapeExchange{Lines: []string{string(raw)}}).cost(price)
	}
	return usd
}

// serveSocket is the provider of one session: it relays the session to the real provider
// and records it, or plays the tape. Parameters: t owns assertions, test and played
// describe the session, live is the credential to record with and w and r are the
// gateway's request.
func serveSocket(t *testing.T, test socketCase, played *socketTape, live *tapeCredential, w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		t.Error(err)
		return
	}
	defer func() { _ = conn.Close() }()
	url := test.host + strings.TrimPrefix(r.URL.RequestURI(), socketBase)
	if live == nil {
		if played.URL != url {
			t.Errorf("the provider accepted %s, the gateway now dials %s", played.URL, url)
		}
		for _, frame := range played.Frames {
			if frame.Provider != "" {
				realtimeSend(conn, socketSound(frame.Provider))
				continue
			}
			_, raw, err := conn.ReadMessage()
			if err != nil || tapeMask(socketSilence(string(raw))) != tapeMask(frame.Gateway) {
				t.Errorf("the gateway sends another frame than the provider accepted (%v)\n on tape: %s\n     now: %s", err, frame.Gateway, raw)
				return
			}
		}
		realtimeHangUp(conn)
		return
	}
	header := http.Header{}
	for name, values := range r.Header {
		if !strings.HasPrefix(name, "Sec-Websocket") && name != "Connection" && name != "Upgrade" {
			header[name] = values
		}
	}
	clean := strings.NewReplacer(live.Key, tapeKey, fmt.Sprint(live.Config["vertex_ai_project_id"]), "tape-project")
	played.URL = clean.Replace(url)
	provider, response, err := websocket.DefaultDialer.Dial("wss"+strings.TrimPrefix(url, "https"), header)
	if err != nil {
		t.Errorf("dial provider: %v %v", err, response)
		return
	}
	defer func() { _ = provider.Close() }()
	frames, ended := make(chan socketFrame), make(chan struct{}, 2)
	pump := func(from, to *websocket.Conn, gateway bool) {
		for {
			kind, raw, err := from.ReadMessage()
			if err != nil {
				ended <- struct{}{}
				return
			}
			text := clean.Replace(socketSilence(string(raw)))
			if gateway {
				frames <- socketFrame{Gateway: text}
			} else {
				frames <- socketFrame{Provider: text}
			}
			_ = to.WriteMessage(kind, raw)
		}
	}
	go pump(conn, provider, true)
	go pump(provider, conn, false)
	for {
		select {
		case frame := <-frames:
			played.Frames = append(played.Frames, frame)
		case <-ended:
			realtimeHangUp(conn)
			return
		}
	}
}

// TestE2ETapeSocket replays recorded WebSocket sessions, see tape. The same variables
// record them again or accept a changed answer.
func TestE2ETapeSocket(t *testing.T) {
	credentials, update := tapeCredentials(t), os.Getenv(tapeUpdateEnv) != ""
	tapes, changed := map[string]*socketTape{}, false
	loadTapes(t, "sockets", &tapes)
	cases := socketCases()
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		t.Run(name, func(t *testing.T) {
			test, played, live := cases[name], tapes[name], credentials[cases[name].provider]
			channel := e2eChannel{ID: tapeChannelID, Type: test.kind, Key: tapeKey, Models: test.model}
			config := maps.Clone(test.config)
			if live != nil {
				played = &socketTape{Recorded: time.Now().UTC().Format(time.RFC3339)}
				channel.Key = live.Key
				for _, secret := range []string{"vertex_ai_project_id", "vertex_ai_adc"} {
					if config != nil {
						config[secret] = live.Config[secret]
					}
				}
			} else {
				require.NotNil(t, played, "record this case first, see tapeKeysEnv")
				vertexai.Cache.Set(tapeVertexToken, tapeKey, cache.DefaultExpiration)
			}
			t.Cleanup(func() { vertexai.Cache.Delete(tapeVertexToken) })
			if config != nil {
				raw, err := json.Marshal(config)
				require.NoError(t, err)
				channel.Config = string(raw)
			}
			served := make(chan struct{})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(served)
				serveSocket(t, test, played, live, w, r)
			}))
			t.Cleanup(provider.Close)
			channel.BaseURL = provider.URL
			if test.kind == channeltype.OpenAI {
				channel.BaseURL += socketBase
			}
			gateway := newRealtimeE2E(t, 0, channel)
			client := &socketClient{t: t, conn: gateway.open(test.path, nil)}
			test.play(client)
			require.NoError(t, client.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
			<-served
			charge, rows := gateway.settle()
			var frames []map[string]any
			for _, frame := range played.Frames {
				var event map[string]any
				if frame.Provider != "" {
					require.NoError(t, json.Unmarshal([]byte(frame.Provider), &event))
					frames = append(frames, event)
				}
			}
			require.EqualValues(t, math.Ceil(test.cost(frames)*500_000-1e-6), charge, "%+v", rows)
			requireEstimate(t, rows, false)
			if live != nil || update {
				played.Client = client.got
				tapes[name], changed = played, true
				t.Logf("cost: %d quota", charge)
				return
			}
			require.Equal(t, played.Client, client.got, "the client must get the same frames")
		})
	}
	if changed {
		saveTapes(t, "sockets", tapes)
		return
	}
	for name := range tapes {
		require.Contains(t, cases, name, "a tape without a test")
	}
}
