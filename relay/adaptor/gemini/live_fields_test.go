package gemini

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// livePricedTools is a budget that admits the listed tools at one quota per use.
type livePricedTools struct {
	*testLiveGate
	names map[string]bool
}

// AdmitHostedTool admits the listed tools. Parameters: name is a canonical name.
func (g livePricedTools) AdmitHostedTool(name string) (int64, error) {
	if !g.names[name] {
		return 0, realtime.ErrHostedToolForbidden
	}
	return 1, nil
}

// TestLiveSetupForwardsDocumentedFields sends every documented setup field in both
// spellings. Google gets all of them, and the gateway reads the same settings from both.
func TestLiveSetupForwardsDocumentedFields(t *testing.T) {
	const camel = `{"setup":{"model":"alias",
		"generationConfig":{"candidateCount":1,"maxOutputTokens":500,"temperature":1,"topP":0.9,"topK":3,"seed":7,"presencePenalty":0.1,
			"frequencyPenalty":0.2,"responseModalities":["AUDIO"],"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}}},
			"mediaResolution":"MEDIA_RESOLUTION_LOW","enableAffectiveDialog":true,"thinkingConfig":{"thinkingLevel":"LOW","includeThoughts":true},
			"translationConfig":{"targetLanguageCode":"pl"}},
		"systemInstruction":{"role":"system","parts":[{"text":"be kind"}]},
		"tools":[{"googleSearch":{"excludeDomains":["example.com"]},"functionDeclarations":[{"name":"f","parameters":{"type":"OBJECT"}}]},{"urlContext":{}}],
		"realtimeInputConfig":{"automaticActivityDetection":{"disabled":true,"silenceDurationMs":100},"activityHandling":"NO_INTERRUPTION","turnCoverage":"TURN_INCLUDES_ALL_INPUT"},
		"sessionResumption":{"transparent":true},"contextWindowCompression":{"triggerTokens":"25600","slidingWindow":{"targetTokens":"12800"}},
		"inputAudioTranscription":{"languageCodes":["en-US"]},"outputAudioTranscription":{},"proactivity":{"proactiveAudio":true,"proactiveVideo":true},
		"historyConfig":{"initialHistoryInClientContent":true},"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"OFF"}],
		"labels":{"team":"a"},"explicitVadSignal":true}}`
	snake := camel
	for _, name := range []string{"generationConfig", "candidateCount", "maxOutputTokens", "topP", "topK", "presencePenalty", "frequencyPenalty",
		"responseModalities", "speechConfig", "mediaResolution", "enableAffectiveDialog", "thinkingConfig", "thinkingLevel", "includeThoughts",
		"translationConfig", "systemInstruction", "googleSearch", "functionDeclarations", "urlContext", "realtimeInputConfig",
		"automaticActivityDetection", "silenceDurationMs", "activityHandling", "turnCoverage", "sessionResumption", "contextWindowCompression",
		"triggerTokens", "slidingWindow", "targetTokens", "inputAudioTranscription", "outputAudioTranscription", "proactiveAudio",
		"proactiveVideo", "historyConfig", "initialHistoryInClientContent", "safetySettings", "explicitVadSignal"} {
		var b strings.Builder
		for _, r := range name {
			if r >= 'A' && r <= 'Z' {
				b.WriteByte('_')
				r += 'a' - 'A'
			}
			b.WriteRune(r)
		}
		snake = strings.ReplaceAll(snake, `"`+name+`"`, `"`+b.String()+`"`)
	}
	require.NotEqual(t, camel, snake)
	rules := liveSetupRules{actual: "operator-live", original: "alias", resource: "models/operator-live",
		gate: livePricedTools{names: map[string]bool{realtime.HostedWebSearch: true, realtime.HostedURLContext: true}}}
	want := strings.Replace(camel, `"model":"alias"`, `"model":"models/operator-live"`, 1)
	for _, raw := range []string{camel, snake} {
		setup, err := parseLiveSetup([]byte(raw), rules)
		require.NoError(t, err)
		require.JSONEq(t, want, string(setup.frame))
		require.Equal(t, realtime.HostedUses{Search: 1, URL: 1}, setup.plan.Declared())
		spend, err := newLiveSpend(newTestLiveGate(-1), setup.priced, nil)
		require.NoError(t, err)
		require.EqualValues(t, 500, spend.allowance)
		require.True(t, spend.manual, "activity detection is off")
		require.True(t, spend.history)
		require.True(t, spend.watching)
	}
}

// TestLiveRefusalsNameTheField checks that the close reason of a refused frame tells the
// caller which field is wrong, and that it fits a close frame.
func TestLiveRefusalsNameTheField(t *testing.T) {
	for raw, want := range map[string]string{
		`{"setup":{"surprise":{}}}`:                                                          `setup.surprise is not a documented Live field`,
		`{"setup":{"usageMetadata":{}}}`:                                                     `setup.usageMetadata is not a documented Live field`,
		`{"setup":{"generationConfig":{"surprise":1}}}`:                                      `setup.generationConfig.surprise is not a documented Live field`,
		`{"setup":{"generation_config":{"response_logprobs":true}}}`:                         `setup.generationConfig.response_logprobs is not supported by the Live API`,
		`{"setup":{"generationConfig":{"candidateCount":2}}}`:                                `setup.generationConfig.candidateCount must be 1`,
		`{"setup":{"generationConfig":{"modelSelectionConfig":{}}}}`:                         `setup.generationConfig.modelSelectionConfig may select a model with other prices and is not supported`,
		`{"setup":{"generationConfig":{"topP":1,"top_p":0}}}`:                                `setup.generationConfig.topP is given in two spellings`,
		`{"setup":{"generationConfig":{"responseModalities":["VIDEO"]}}}`:                    `setup.generationConfig.responseModalities can be VIDEO only with setup.avatarConfig`,
		`{"setup":{"realtimeInputConfig":{"automaticActivityDetection":{"surprise":1}}}}`:    `setup.realtimeInputConfig.automaticActivityDetection.surprise is not a documented Live field`,
		`{"setup":{"tools":[{"functionDeclarations":[{"name":"f"}]},{"googleSearch":{}}]}}`:  `setup.tools[1].googleSearch cannot be billed by this session`,
		`{"setup":{"tools":[{}]}}`:                                                           `setup.tools[0] names no tool`,
		`{"setup":{"sessionResumption":{"handle":"x"}}}`:                                     `setup.sessionResumption.handle is not valid for this key and model, or has expired`,
		`{"setup":{"sessionResumption":5}}`:                                                  `setup.sessionResumption must be an object`,
		`{"setup":{"model":"models/another"}}`:                                               `setup.model differs from the model of the request`,
		`{"clientContent":{}}`:                                                               `the first frame must be setup`,
		`{"setup":{"` + strings.Repeat("ä", 200) + `":1}}`:                                   ``,
		`{"setup":{"generationConfig":{"thinkingConfig":{"surprise":1},"temperature":0.5}}}`: `setup.generationConfig.thinkingConfig.surprise is not a documented Live field`,
	} {
		_, err := parseLiveSetup([]byte(raw), liveSetupRules{actual: "m", original: "alias", resource: "models/m", gate: newTestLiveGate(-1)})
		require.ErrorIs(t, err, ErrLiveProtocol, raw)
		reason := liveRefusalReason("gemini_live_invalid_setup", err)
		require.LessOrEqual(t, len(reason), 123)
		require.True(t, strings.HasPrefix(reason, "gemini_live_invalid_setup: "+want[:min(len(want), 90)]), "%s: %s", raw, reason)
	}
	for raw, want := range map[string]string{
		`{"setup":{}}`:                                                    `setup can be sent only once, as the first frame`,
		`{"usageMetadata":{}}`:                                            `usageMetadata is not a documented Live field`,
		`{"realtimeInput":{"surprise":1}}`:                                `realtimeInput.surprise is not a documented Live field`,
		`{"client_content":{"turns":[],"x":1}}`:                           `clientContent.x is not a documented Live field`,
		`{"toolResponse":{}}`:                                             `toolResponse.functionResponses is missing`,
		`{"contextUpdate":{"tools":[]}}`:                                  `contextUpdate.tools must be an object`,
		`{"realtimeInput":{},"clientContent":{}}`:                         `expected one Live client operation`,
		`{"realtimeInput":null}`:                                          `realtimeInput must be an object`,
		`{"toolResponse":{"functionResponses":1}}`:                        `toolResponse.functionResponses must be a list`,
		`{"toolResponse":{"functionResponses":[{"id":"a","error":"x"}]}}`: `toolResponse.functionResponses[0].error is not a documented Live field`,
	} {
		_, err := prepareLiveClientFrame([]byte(raw))
		require.ErrorIs(t, err, ErrLiveProtocol, raw)
		require.Contains(t, err.Error(), want, raw)
	}
}

// TestLiveClientFrameKeepsBytes checks that a frame in the usual spelling reaches Google
// unchanged and that another spelling is read alike.
func TestLiveClientFrameKeepsBytes(t *testing.T) {
	usual := []byte(`{ "clientContent" : {"turns":[{"parts":[{"inline_data":{"mime_type":"text/plain","data":"YQ=="}}]}], "turnComplete":true} }`)
	frame, err := prepareLiveClientFrame(usual)
	require.NoError(t, err)
	require.Equal(t, string(usual), string(frame.data))
	require.True(t, frame.work)
	frame, err = prepareLiveClientFrame([]byte(`{"client_content":{"turns":[],"turn_complete":true}}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"clientContent":{"turns":[],"turnComplete":true}}`, string(frame.data))
}

// TestLiveFunctionResponseStream lets a function answer in several parts. The call stays
// open until a part without willContinue.
func TestLiveFunctionResponseStream(t *testing.T) {
	var state liveToolState
	require.NoError(t, state.observe([]byte(`{"toolCall":{"functionCalls":[{"id":"a","name":"f"},{"id":"b","name":"f"}]}}`), 1))
	part := func(id, fields string) error {
		_, err := state.accept([]byte(`{"toolResponse":{"functionResponses":[{"id":"` + id + `","name":"f","response":{}` + fields + `}]}}`))
		return err
	}
	require.NoError(t, part("a", `,"willContinue":true,"scheduling":"SILENT"`))
	require.NoError(t, part("a", `,"willContinue":true`))
	require.NoError(t, part("b", ``))
	require.Error(t, part("b", `,"willContinue":true`), "b is finished")
	require.NoError(t, part("a", `,"willContinue":false`))
	require.Error(t, part("a", ``), "a is finished")
	require.NoError(t, state.observe([]byte(`{"toolCall":{"functionCalls":[{"id":"c","name":"f"}]}}`), 2))
	require.ErrorContains(t, part("c", `,"willContinue":"yes"`), "willContinue must be a boolean")
	require.NoError(t, state.observe([]byte(`{"toolCallCancellation":{"ids":["c"]}}`), 2))
	require.Error(t, part("c", `,"willContinue":true`), "a cancelled call takes nothing more")
}

// TestLiveHistoryStartsNoTurn checks that the initial history does not count as a request,
// and that an image can be one when the model may answer it by itself.
func TestLiveHistoryStartsNoTurn(t *testing.T) {
	complete, image := []byte(`{"clientContent":{"turns":[],"turnComplete":true}}`), []byte(`{"realtimeInput":{"video":{}}}`)
	broken := liveSessionEnd{}
	spend := &liveSpend{gate: newTestLiveGate(-1), allowance: 100, history: true}
	spend.asked(complete)
	require.False(t, spend.ended(broken, false), "history was filled")
	spend.asked(complete)
	require.True(t, spend.ended(broken, false), "the next content asks for an answer")
	require.False(t, func() bool { s := &liveSpend{gate: newTestLiveGate(-1)}; s.asked(image); return s.ended(broken, false) }())
	require.True(t, func() bool {
		s := &liveSpend{gate: newTestLiveGate(-1), watching: true}
		s.asked(image)
		return s.ended(broken, false)
	}())
}

// TestLiveHandleSeal covers what the sealed handle binds and which instances can open it.
func TestLiveHandleSeal(t *testing.T) {
	now := time.Now()
	owner := liveHandleOwner{user: 1, token: 23, model: "m"}
	handle := liveHandle{Channel: 4, ChannelUUID: "u", Resource: "models/m", Context: 77, Issued: now.Unix(), Provider: "google"}
	first, err := newLiveHandleCipher("shared secret")
	require.NoError(t, err)
	text, err := sealLiveHandle(first, owner, handle)
	require.NoError(t, err)
	require.NotContains(t, text, "google")

	// Another instance with the same SESSION_SECRET, and one with none.
	second, err := newLiveHandleCipher("shared secret")
	require.NoError(t, err)
	opened, err := openLiveHandle(second, owner, text, now.Add(23*time.Hour))
	require.NoError(t, err)
	require.Equal(t, handle, *opened)
	random, err := newLiveHandleCipher("")
	require.NoError(t, err)
	_, err = openLiveHandle(random, owner, text, now)
	require.ErrorIs(t, err, errLiveHandle)
	another, err := newLiveHandleCipher("")
	require.NoError(t, err)
	local, err := sealLiveHandle(random, owner, handle)
	require.NoError(t, err)
	_, err = openLiveHandle(another, owner, local, now)
	require.ErrorIs(t, err, errLiveHandle, "random keys differ")

	_, err = openLiveHandle(first, owner, text, now.Add(25*time.Hour))
	require.ErrorIs(t, err, errLiveHandle, "expired")
	for name, stranger := range map[string]liveHandleOwner{
		"user": {user: 2, token: 23, model: "m"}, "token": {user: 1, token: 24, model: "m"}, "model": {user: 1, token: 23, model: "n"},
		// Numbers that would join to the same text without a separator.
		"digits": {user: 12, token: 3, model: "m"},
	} {
		_, err = openLiveHandle(first, stranger, text, now)
		require.ErrorIs(t, err, errLiveHandle, name)
	}
}

// TestLiveResumptionOfAMovedChannel refuses a handle after the operator pointed the
// channel to another project, and leaves other fields of an update untouched.
func TestLiveResumptionOfAMovedChannel(t *testing.T) {
	owner := liveHandleOwner{user: 1, token: 2, model: "m"}
	before := &liveResumption{owner: owner, channel: 3, channelUUID: "u", resource: "projects/a/models/m"}
	data := before.rewrite([]byte(`{"session_resumption_update":{"new_handle":"google","resumable":true},"goAway":{"timeLeft":"10s"}}`), 5)
	var frame struct {
		Update struct {
			Handle    string `json:"new_handle"`
			Resumable bool   `json:"resumable"`
		} `json:"session_resumption_update"`
		Away json.RawMessage `json:"goAway"`
	}
	require.NoError(t, json.Unmarshal(data, &frame))
	require.True(t, frame.Update.Resumable)
	require.JSONEq(t, `{"timeLeft":"10s"}`, string(frame.Away))
	config := json.RawMessage(`{"handle":"` + frame.Update.Handle + `"}`)
	handle, err := before.open(config)
	require.NoError(t, err)
	require.Equal(t, "google", handle.Provider)
	require.EqualValues(t, 5, handle.Context)
	after := *before
	after.resource = "projects/b/models/m"
	_, err = after.open(config)
	require.ErrorIs(t, err, ErrLiveProtocol)

	// Without an identity the handle is withheld instead of leaking.
	var nobody *liveResumption
	require.JSONEq(t, `{"sessionResumptionUpdate":{"newHandle":"","resumable":false}}`,
		string(nobody.rewrite([]byte(`{"sessionResumptionUpdate":{"newHandle":"google","resumable":true}}`), 5)))
	require.JSONEq(t, `{"sessionResumptionUpdate":{}}`, string(nobody.rewrite([]byte(`{"sessionResumptionUpdate":{}}`), 5)))
}
