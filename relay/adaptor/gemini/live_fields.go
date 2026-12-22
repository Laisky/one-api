package gemini

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
)

// liveMaxCloseReason is the most bytes that a WebSocket close reason can have.
const liveMaxCloseReason = 123

// liveRefusal is the refusal of a client frame. Its text names a field of the protocol
// and never contains a value of the caller. It matches ErrLiveProtocol.
type liveRefusal struct{ path, problem string }

// Error returns the field and what is wrong with it. Parameters: none.
func (r *liveRefusal) Error() string { return strings.TrimSpace(r.path + " " + r.problem) }

// Is reports whether target is the class of all refused frames. Parameters: target is
// the error that errors.Is compares.
func (r *liveRefusal) Is(target error) bool { return target == ErrLiveProtocol }

// refuseLive builds a refusal. Parameters: path is the field and problem completes the
// sentence that starts with it. Returns: the error with a stack.
func refuseLive(path, problem string) error {
	return errors.WithStack(&liveRefusal{path: path, problem: problem})
}

// liveRefusalReason returns the close reason of a refused frame. Parameters: code is the
// stable reason and err the refusal. Returns: the code, followed by the refused field
// when it is known. Field names come from the caller, so only the characters of protocol
// names remain and the text fits a close frame.
func liveRefusalReason(code string, err error) string {
	var refusal *liveRefusal
	if !errors.As(err, &refusal) {
		return code
	}
	text := strings.Map(func(r rune) rune {
		if r >= ' ' && r <= '~' {
			return r
		}
		return '?'
	}, code+": "+refusal.Error())
	return text[:min(len(text), liveMaxCloseReason)]
}

// liveMessage describes one protocol message. An open message is forwarded unchanged; a
// closed one admits only the documented fields, so that a new field cannot change what a
// session costs without being noticed.
type liveMessage struct {
	// fields holds the documented fields. A nil message is an open value.
	fields map[string]*liveMessage
	// refused explains documented fields that this gateway does not forward.
	refused map[string]string
	// repeated means that the value is a list of this message.
	repeated bool
}

// liveOpen returns a closed message whose fields have open values. Parameters: names are
// the documented fields. Returns: the message.
func liveOpen(names ...string) *liveMessage {
	fields := make(map[string]*liveMessage, len(names))
	for _, name := range names {
		fields[name] = nil
	}
	return &liveMessage{fields: fields}
}

// with returns the message after adding fields with a described value. Parameters: name
// is the field and value its message.
func (m *liveMessage) with(name string, value *liveMessage) *liveMessage {
	m.fields[name] = value
	return m
}

// refusing returns the message after naming documented fields that are not forwarded.
// Parameters: problem explains the refusal of names.
func (m *liveMessage) refusing(problem string, names ...string) *liveMessage {
	if m.refused == nil {
		m.refused = make(map[string]string, len(names))
	}
	for _, name := range names {
		m.refused[name] = problem
	}
	return m
}

const (
	liveNotSupported    = "is not supported by the Live API"
	liveUndocumented    = "is not a documented Live field"
	liveUnmeteredTool   = "has no supported billing path; declare your own function instead"
	liveChangesTheModel = "may select a model with other prices and is not supported"
)

// The documented messages of BidiGenerateContent on both of Google's platforms.
// Sources, read 2026-12-22: https://ai.google.dev/api/live,
// https://docs.cloud.google.com/gemini-enterprise-agent-platform/reference/models/live-api and
// https://github.com/googleapis/js-genai/blob/main/src/converters/_live_converters.ts
var (
	liveContentMessage = liveOpen("role", "parts")

	liveGenerationMessage = liveOpen("candidateCount", "maxOutputTokens", "temperature", "topP", "topK", "seed",
		"presencePenalty", "frequencyPenalty", "responseModalities", "speechConfig", "mediaResolution",
		"enableAffectiveDialog", "translationConfig", "audioTranscriptionConfig", "enableEnhancedCivicAnswers", "responseFormat").
		with("thinkingConfig", liveOpen("thinkingLevel", "thinkingBudget", "includeThoughts")).
		refusing(liveNotSupported, "responseLogprobs", "logprobs", "responseMimeType", "responseSchema", "responseJsonSchema",
			"stopSequence", "stopSequences", "skipResponseCache", "audioTimestamp").
		refusing(liveChangesTheModel, "routingConfig", "modelSelectionConfig", "modelConfig")

	liveSetupMessage = liveOpen("model", "tools", "inputAudioTranscription", "outputAudioTranscription",
		"safetySettings", "labels", "explicitVadSignal").
		with("generationConfig", liveGenerationMessage).
		with("systemInstruction", liveContentMessage).
		with("realtimeInputConfig", liveOpen("activityHandling", "turnCoverage").
			with("automaticActivityDetection", liveOpen("disabled", "startOfSpeechSensitivity", "endOfSpeechSensitivity",
				"prefixPaddingMs", "silenceDurationMs"))).
		with("sessionResumption", liveOpen("handle", "transparent")).
		with("contextWindowCompression", liveOpen("triggerTokens").with("slidingWindow", liveOpen("targetTokens"))).
		with("proactivity", liveOpen("proactiveAudio", "proactiveVideo")).
		with("historyConfig", liveOpen("initialHistoryInClientContent")).
		with("avatarConfig", liveOpen("avatarName", "audioBitrateBps", "videoBitrateBps").
			with("customizedAvatar", liveOpen("imageMimeType", "imageData")))

	liveToolMessage = liveOpen("functionDeclarations", "googleSearch", "googleSearchRetrieval", "enterpriseWebSearch",
		"googleMaps", "codeExecution", "urlContext", "retrieval").
		refusing(liveUnmeteredTool, "computerUse", "fileSearch", "mcpServers", "exaAiSearch", "parallelAiSearch")

	liveClientMessage = (&liveMessage{fields: map[string]*liveMessage{}}).
				with("clientContent", liveOpen("turns", "turnComplete")).
				with("realtimeInput", liveOpen("audio", "video", "text", "mediaChunks", "audioStreamEnd", "activityStart",
			"activityEnd", "mediaResolution")).
		with("toolResponse", (&liveMessage{fields: map[string]*liveMessage{}}).
			with("functionResponses", liveOpen("id", "name", "response", "parts", "willContinue", "scheduling").list())).
		with("contextUpdate", (&liveMessage{fields: map[string]*liveMessage{}}).
			with("systemInstruction", liveContentMessage).
			with("tools", liveOpen("tools"))).
		refusing("can be sent only once, as the first frame", "setup")
)

// list returns the message as the element of a repeated field. Parameters: none.
func (m *liveMessage) list() *liveMessage {
	m.repeated = true
	return m
}

// normalize checks one value against its message and spells its field names the way the
// rest of the gateway reads them. Google's JSON accepts both googleSearch and
// google_search. Parameters: path names the value for refusals and raw is validated JSON.
// Returns: the value, the same bytes when no name changed, or a refusal.
func (m *liveMessage) normalize(path string, raw json.RawMessage) (json.RawMessage, error) {
	if m == nil || string(raw) == "null" {
		return raw, nil
	}
	if m.repeated {
		return m.normalizeList(path, raw)
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, refuseLive(path, "must be an object")
	}
	result, changed := make(map[string]json.RawMessage, len(object)), false
	for key, value := range object {
		name, message, err := m.field(livePath(path, key), key)
		if err != nil {
			return nil, err
		}
		if _, twice := object[name]; twice && name != key {
			return nil, refuseLive(livePath(path, name), "is given in two spellings")
		}
		next, err := message.normalize(livePath(path, name), value)
		if err != nil {
			return nil, err
		}
		changed = changed || name != key || len(next) != len(value) || string(next) != string(value)
		result[name] = next
	}
	if !changed {
		return raw, nil
	}
	encoded, err := json.Marshal(result)
	return encoded, errors.Wrap(err, "encode Live message")
}

// normalizeList applies normalize to every element. Parameters and returns: as there.
func (m *liveMessage) normalizeList(path string, raw json.RawMessage) (json.RawMessage, error) {
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil, refuseLive(path, "must be a list")
	}
	element, changed := *m, false
	element.repeated = false
	for i, value := range list {
		next, err := element.normalize(path+"["+strconv.Itoa(i)+"]", value)
		if err != nil {
			return nil, err
		}
		changed = changed || string(next) != string(value)
		list[i] = next
	}
	if !changed {
		return raw, nil
	}
	encoded, err := json.Marshal(list)
	return encoded, errors.Wrap(err, "encode Live list")
}

// field resolves one key. Parameters: path names it for refusals and key is its spelling
// by the caller. Returns: the documented name and message, or a refusal.
func (m *liveMessage) field(path, key string) (string, *liveMessage, error) {
	name := key
	if strings.Contains(key, "_") {
		name = liveCamelCase(key)
	}
	if message, ok := m.fields[name]; ok {
		return name, message, nil
	}
	if problem, ok := m.refused[name]; ok {
		return "", nil, refuseLive(path, problem)
	}
	return "", nil, refuseLive(path, liveUndocumented)
}

// livePath joins the name of a field to its parent. Parameters: path is the parent,
// empty for a top-level field, and name the field.
func livePath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// liveCamelCase converts an original protobuf name to its JSON name. Parameters: name is
// such as google_search. Returns: such as googleSearch.
func liveCamelCase(name string) string {
	var b strings.Builder
	upper := false
	for i := range len(name) {
		c := name[i]
		if c == '_' {
			upper = true
			continue
		}
		if upper && c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		upper = false
		b.WriteByte(c)
	}
	return b.String()
}
