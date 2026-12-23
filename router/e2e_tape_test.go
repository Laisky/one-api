package router

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/vertexai"
)

// A tape is recorded traffic of a real provider. Every tape test sends a client request
// through the shipped router; the provider's side is played from the tape. The test
// requires three things: the gateway sends what the provider accepted when the tape was
// recorded, the client gets the same answer, and the charge is what the provider's own
// receipt costs at the published price that the test states.
//
//	go test ./router -run TestE2ETape                              replays, without a network
//	ONEAPI_TAPE_UPDATE=1 go test ./router -run TestE2ETape         accepts changed client answers
//	ONEAPI_TAPE_KEYS=keys.json go test ./router -run 'TestE2ETape/openai/chat'
//	                                                               records again; costs money
//
// The key file maps a provider name to its {"key", "config"} and must stay outside the
// repository. A tape holds no request headers, and the recorder replaces the key and every
// account name of the config.
const (
	tapeDir       = "testdata/tapes"
	tapeKeysEnv   = "ONEAPI_TAPE_KEYS"
	tapeUpdateEnv = "ONEAPI_TAPE_UPDATE"
	// tapeChannelID is the channel of every tape test, and tapeKey its credential on replay.
	tapeChannelID = 939911
	tapeKey       = "tape-key"
	// tapeVertexToken is where the Vertex AI adaptor keeps the access token of the channel.
	tapeVertexToken = "vertexai-token-939911"
	// tapeNeurons is the only response header with a cost; Cloudflare sends it.
	tapeNeurons = "cf-ai-neurons"
)

// tapeExchange is one request of the gateway and the provider's answer.
type tapeExchange struct {
	Method string `json:"method"`
	URL    string `json:"url"`
	// Request is the JSON body; a body of another type is only named.
	Request json.RawMessage   `json:"request,omitempty"`
	Status  int               `json:"status"`
	Type    string            `json:"type"`
	Header  map[string]string `json:"header,omitempty"`
	// Lines is the answer split after each newline, Base64 an answer that is not text.
	Lines  []string `json:"lines,omitempty"`
	Base64 []byte   `json:"base64,omitempty"`
}

// body returns the provider's answer.
func (e *tapeExchange) body() string {
	if len(e.Base64) > 0 {
		return string(e.Base64)
	}
	return strings.Join(e.Lines, "")
}

// tape is the recording of one test case.
type tape struct {
	Recorded  string          `json:"recorded"`
	Exchanges []*tapeExchange `json:"exchanges"`
	// Answers are what the client received for each of its requests, ids masked.
	Answers []tapeAnswer `json:"answers"`
}

// tapeAnswer is one answer of the gateway to its client.
type tapeAnswer struct {
	Status int      `json:"status"`
	Lines  []string `json:"lines"`
}

// tapeCredential is the entry of a provider in the key file.
type tapeCredential struct {
	Key    string         `json:"key"`
	Config map[string]any `json:"config"`
}

// tapeAccount matches names of accounts that providers put into their answers.
var tapeAccount = regexp.MustCompile(`\b(org|proj|ak|user|acct)[-_][A-Za-z0-9]{10,}`)

// tapeVolatile matches identifiers and times that differ between two runs of the gateway.
var tapeVolatile = regexp.MustCompile(`\b(resp|msg|chatcmpl|toolu|call|rs|fc|item|ws|srvtoolu|chatcmpl-tool|oneapi)[-_][A-Za-z0-9:_-]{6,}|request id: [0-9]+|"(created|created_at|completed_at)":[0-9.]+`)

// tapeMask replaces what tapeVolatile matches by a number, the same one for the same
// identifier, so that a masked text still shows which ids refer to each other. Names of
// JSON members and events have small letters only and stay. Parameters: text is any text of a tape.
func tapeMask(text string) string {
	names := map[string]string{}
	return tapeVolatile.ReplaceAllStringFunc(text, func(id string) string {
		if strings.Trim(id, "abcdefghijklmnopqrstuvwxyz_") == "" {
			return id
		}
		if member, _, ok := strings.Cut(id, `":`); ok {
			return member + `":0`
		}
		if names[id] == "" {
			names[id] = fmt.Sprintf("id%d", len(names)+1)
		}
		return names[id]
	})
}

// tapeSplit splits text after every newline. Parameters: text is an answer.
func tapeSplit(text string) []string { return strings.SplitAfter(text, "\n") }

// tapeRun is one tape test while it runs: the gateway, its client and the tape.
type tapeRun struct {
	*e2eEnv
	t        *testing.T
	provider tapeProvider
	tape     *tape
	// live is the credential of the provider while the tape is recorded.
	live    *tapeCredential
	replace *strings.Replacer
	mu      sync.Mutex
	next    int
	answers []tapeAnswer
	charges []int64
	// calls counts, for each client request, the exchanges made up to its end.
	calls []int
}

// loadTapes reads a file of tapes. Parameters: t owns assertions, name is that of the file
// and tapes receives the tapes by case name; it stays empty when none is recorded.
func loadTapes(t *testing.T, name string, tapes any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(tapeDir, name+".json"))
	if os.IsNotExist(err) {
		return
	}
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, tapes))
}

// saveTapes writes a file of tapes. Parameters: t owns assertions, name is that of the
// file and tapes are all its tapes by case name.
func saveTapes(t *testing.T, name string, tapes any) {
	t.Helper()
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", " ")
	require.NoError(t, encoder.Encode(tapes))
	require.NoError(t, os.MkdirAll(tapeDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tapeDir, name+".json"), []byte(out.String()), 0o644))
}

// tapeCredentials reads the key file, if one is given. Parameters: t owns assertions.
// Returns: the credentials by provider, nil on replay.
func tapeCredentials(t *testing.T) map[string]*tapeCredential {
	t.Helper()
	path := os.Getenv(tapeKeysEnv)
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var out map[string]*tapeCredential
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// newTapeRun starts the gateway of one test. Parameters: t owns it, provider describes the
// channel, played is the tape to replay and live the credential to record a new one with.
func newTapeRun(t *testing.T, provider tapeProvider, played *tape, live *tapeCredential) *tapeRun {
	t.Helper()
	run := &tapeRun{t: t, provider: provider, tape: played, live: live}
	channel := e2eChannel{ID: tapeChannelID, Type: provider.kind, Key: tapeKey, BaseURL: provider.base, Models: provider.models(), ModelConfigs: provider.modelConfigs}
	config := maps.Clone(provider.config)
	if live != nil {
		run.tape = &tape{Recorded: time.Now().UTC().Format(time.RFC3339)}
		channel.Key = live.Key
		pairs := []string{live.Key, tapeKey}
		for name, placeholder := range provider.config {
			value, _ := live.Config[name].(string)
			if secret, _ := placeholder.(string); strings.HasPrefix(secret, "tape-") && value != "" {
				config[name] = value
				pairs = append(pairs, value, secret)
			}
		}
		run.replace = strings.NewReplacer(pairs...)
	} else {
		vertexai.Cache.Set(tapeVertexToken, tapeKey, cache.DefaultExpiration)
	}
	t.Cleanup(func() { vertexai.Cache.Delete(tapeVertexToken) })
	if len(config) > 0 {
		raw, err := json.Marshal(config)
		require.NoError(t, err)
		channel.Config = string(raw)
	}
	run.e2eEnv = newE2EEnv(t, run.answer, channel)
	return run
}

// answer plays or records the provider's side of one exchange. Parameters: call is the
// gateway's request. Returns: the provider's answer.
func (r *tapeRun) answer(call e2eCall) e2eReply {
	r.mu.Lock()
	defer r.mu.Unlock()
	url := "https://" + call.Host + call.Path
	if call.Query != "" {
		url += "?" + call.Query
	}
	if r.live != nil {
		exchange, err := r.record(url, call)
		if err != nil {
			r.t.Errorf("record %s: %v", call.Path, err)
			return e2eReply{Status: http.StatusTeapot}
		}
		r.tape.Exchanges = append(r.tape.Exchanges, exchange)
		return e2eReply{Status: exchange.Status, ContentType: exchange.Type, Header: exchange.Header, Body: exchange.body()}
	}
	if r.next >= len(r.tape.Exchanges) {
		r.t.Errorf("the gateway sent a request that the tape does not have: %s %s", call.Method, url)
		return e2eReply{Status: http.StatusTeapot}
	}
	want := r.tape.Exchanges[r.next]
	r.next++
	if want.Method != call.Method || want.URL != url {
		r.t.Errorf("the provider answered %s %s, the gateway now sends %s %s", want.Method, want.URL, call.Method, url)
	}
	r.requireSameRequest(want.Request, tapeRequest(call))
	return e2eReply{Status: want.Status, ContentType: want.Type, Header: want.Header, Body: want.body()}
}

// requireSameRequest compares two JSON bodies whatever the order of their members.
// Parameters: want is the body on the tape and got the body the gateway sends now.
func (r *tapeRun) requireSameRequest(want, got json.RawMessage) {
	var a, b any
	if json.Unmarshal(want, &a) != nil || json.Unmarshal(got, &b) != nil {
		r.t.Errorf("a tape request must be JSON: %s and %s", want, got)
		return
	}
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	if tapeMask(string(left)) != tapeMask(string(right)) {
		r.t.Errorf("the gateway sends another request than the provider accepted\n on tape: %s\n     now: %s", left, right)
	}
}

// tapeRequest returns the body of a request as a tape stores it. Parameters: call is the
// gateway's request.
func tapeRequest(call e2eCall) json.RawMessage {
	if json.Valid(call.Raw) {
		return call.Raw
	}
	kind, _, _ := strings.Cut(call.Header.Get("Content-Type"), ";")
	name, _ := json.Marshal(kind)
	return name
}

// record sends one request to the real provider. Parameters: url and call are the gateway's
// request. Returns: the exchange without credentials or account names.
func (r *tapeRun) record(url string, call e2eCall) (*tapeExchange, error) {
	request, err := http.NewRequestWithContext(r.t.Context(), call.Method, url, strings.NewReader(string(call.Raw)))
	if err != nil {
		return nil, err
	}
	request.Header = call.Header.Clone()
	request.Header.Del("Accept-Encoding")
	response, err := (&http.Client{Timeout: 2 * time.Minute}).Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	exchange := &tapeExchange{Method: call.Method, URL: r.replace.Replace(url), Status: response.StatusCode,
		Type: response.Header.Get("Content-Type"), Request: json.RawMessage(r.replace.Replace(string(tapeRequest(call))))}
	if strings.HasPrefix(exchange.Type, "audio/") {
		exchange.Base64 = raw
	} else {
		exchange.Lines = tapeSplit(tapeAccount.ReplaceAllString(r.replace.Replace(string(raw)), "$1-tape"))
	}
	if neurons := response.Header.Get(tapeNeurons); neurons != "" {
		exchange.Header = map[string]string{tapeNeurons: neurons}
	}
	return exchange, nil
}

// send posts one client request and keeps the answer and the charge. Parameters: path and
// body are the request. Returns: the body of the answer.
func (r *tapeRun) send(path, body string) string {
	r.t.Helper()
	if r.live != nil {
		time.Sleep(r.provider.pause)
	}
	before := r.ledger(r.t)
	res := r.post(r.t, path, body)
	after := r.ledger(r.t)
	r.charges = append(r.charges, before.UserQuota-after.UserQuota)
	r.calls = append(r.calls, r.upstream.total())
	text := tapeMask(res.Body)
	if strings.HasPrefix(res.Header.Get("Content-Type"), "audio/") {
		text = base64.StdEncoding.EncodeToString([]byte(res.Body))
	}
	r.answers = append(r.answers, tapeAnswer{Status: res.Code, Lines: tapeSplit(text)})
	if before.UserQuota != after.UserQuota {
		r.requireSettled(r.t, res, before, before.UserQuota-after.UserQuota, false)
	}
	return res.Body
}

// TestE2ETape replays the traffic that real providers sent, see tape.
func TestE2ETape(t *testing.T) {
	credentials, update := tapeCredentials(t), os.Getenv(tapeUpdateEnv) != ""
	for _, provider := range tapeProviders() {
		t.Run(provider.name, func(t *testing.T) {
			tapes, changed := map[string]*tape{}, false
			loadTapes(t, provider.name, &tapes)
			cases := provider.cases()
			for _, name := range slices.Sorted(maps.Keys(cases)) {
				t.Run(name, func(t *testing.T) {
					live, played := credentials[provider.name], tapes[name]
					if credentials != nil && live == nil {
						t.Skip("no key to record with")
					}
					if live == nil {
						require.NotNil(t, played, "record this case first, see tapeKeysEnv")
					}
					run := newTapeRun(t, provider, played, live)
					if live != nil {
						t.Cleanup(run.logFailure)
					}
					cases[name](run)
					run.requireCharges()
					if live != nil {
						t.Logf("cost: %d quota", sumCharges(run.charges))
					}
					if live != nil || update {
						if !t.Failed() {
							run.tape.Answers = run.answers
							tapes[name], changed = run.tape, true
						}
						return
					}
					require.Equal(t, len(played.Exchanges), run.next, "the gateway must make every request of the tape")
					require.Equal(t, played.Answers, run.answers, "the client must get the same answer")
				})
			}
			if changed {
				saveTapes(t, provider.name, tapes)
				return
			}
			for name := range tapes {
				require.Contains(t, cases, name, "a tape without a test")
			}
		})
	}
}

// logFailure prints the traffic of a recording that failed its own checks.
func (r *tapeRun) logFailure() {
	if !r.t.Failed() {
		return
	}
	for _, exchange := range r.tape.Exchanges {
		r.t.Logf("provider HTTP %d %s\n%s\n%.3000s", exchange.Status, exchange.URL, exchange.Request, exchange.body())
	}
	for _, answer := range r.answers {
		r.t.Logf("client HTTP %d\n%.3000s", answer.Status, strings.Join(answer.Lines, ""))
	}
}

// sumCharges adds up charges. Parameters: charges are quota amounts.
func sumCharges(charges []int64) (total int64) {
	for _, charge := range charges {
		total += charge
	}
	return total
}
