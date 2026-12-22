package openai

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/channeltype"
	rmeta "github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/realtime"
)

const (
	// realtimeTranslationPath and azureTranslationPath are the documented WebSocket
	// paths of the Realtime translation API.
	realtimeTranslationPath = "/v1/realtime/translations"
	azureTranslationPath    = "/openai/v1/realtime/translations"
	// safetyIdentifierHeader carries the caller's hashed end-user id to the provider.
	safetyIdentifierHeader = "OpenAI-Safety-Identifier"
)

// RealtimeTranslationHandler relays one Realtime translation session. The provider is
// dialed before the caller is upgraded, so a refused handshake is an ordinary HTTP
// error and another channel can still be tried. Source audio is funded by the session
// control's budget before it is forwarded.
//
// Parameters:
//   - c: the routed request with an attached RealtimeSessionControl.
//   - meta: the channel metadata.
//
// Returns:
//   - *rmodel.ErrorWithStatusCode: a failure before any audio was forwarded.
//   - *rmodel.Usage: the measured audio as estimated duration records, because the
//     provider reports no usage for these sessions.
func RealtimeTranslationHandler(c *gin.Context, meta *rmeta.Meta) (*rmodel.ErrorWithStatusCode, *rmodel.Usage) {
	lg := gmw.GetLogger(c)
	control := GetRealtimeSessionControl(c)
	if control.Budget == nil {
		return ErrorWrapper(errors.New("a translation session requires a duration budget"), "missing_session_budget", http.StatusInternalServerError), nil
	}
	dialURL, err := realtimeTranslationURL(meta)
	if err != nil {
		return ErrorWrapper(errors.Wrap(err, "resolve the translation URL"), "upstream_url_resolve_failed", http.StatusBadGateway), nil
	}
	started := time.Now()
	upstream, failure := dialProviderWebSocket(c.Request.Context(), lg, "realtime translation", dialURL, realtimeTranslationHeader(c.Request, meta))
	if failure != nil {
		return failure, nil
	}
	defer func() { _ = upstream.Close() }()
	client, err := UpgradeLiveClient(c)
	if err != nil {
		// The upgrader has already answered the HTTP request.
		return ErrorWrapper(err, "ws_upgrade_failed", http.StatusBadRequest), nil
	}
	defer func() { _ = client.Close() }()
	upstream.SetReadLimit(liveMessageReadLimit)
	client.SetReadLimit(liveMessageReadLimit)

	session := newTranslationSession(lg, meta, control.Budget)
	pump := &livePump{lg: lg, client: client, upstream: upstream, policy: session, control: session,
		timings: control.Link.For(dialURL, providerlink.UnprovenSilence), upstreamDone: make(chan struct{})}
	session.started, session.providerLost = started, func() bool { return pump.lost }
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		select {
		case <-control.Stopping:
			session.Stop(&LiveStop{Code: realtimeShutdownCode, Message: "the gateway is restarting; start a new translation session"})
		case <-pump.upstreamDone:
		}
	}()
	pump.run()
	<-watching

	ledger := realtime.NewLedger()
	ledger.Records = session.meter.Records()
	return nil, RealtimeLedgerUsage(ledger)
}

// realtimeTranslationURL returns the provider handshake URL. The query carries only the
// mapped model, which on Azure is the deployment name. Parameters: m is the channel
// metadata. Returns: a validated URL, or an error for an unusable channel URL.
func realtimeTranslationURL(m *rmeta.Meta) (string, error) {
	path := realtimeTranslationPath
	if m.ChannelType == channeltype.Azure {
		path = azureTranslationPath
	}
	target, err := realtimeWebSocketTarget(m, path)
	if err != nil {
		return "", err
	}
	target.RawQuery = url.Values{"model": {m.ActualModelName}}.Encode()
	return ValidateProviderWebSocketURL(target.String())
}

// realtimeTranslationHeader builds the provider handshake headers. Parameters: request
// is the caller's handshake and m the channel metadata. Returns: the channel credential
// plus the caller's safety identifier and non-credential subprotocols.
func realtimeTranslationHeader(request *http.Request, m *rmeta.Meta) http.Header {
	header := http.Header{}
	setRealtimeCredential(header, m)
	if id := request.Header.Get(safetyIdentifierHeader); id != "" {
		header.Set(safetyIdentifierHeader, id)
	}
	if protocols := NegotiateRealtimeSubprotocols(request); len(protocols) > 0 {
		header.Set("Sec-WebSocket-Protocol", strings.Join(protocols, ", "))
	}
	return header
}

// translationSession is the accounting and client policy of one translation session. It
// implements LiveControl and liveClientFilter and is safe for concurrent use.
type translationSession struct {
	lg          glog.Logger
	meter       *realtime.TranslationMeter
	budget      realtime.DurationBudget
	boundModel  string
	originModel string
	updates     int
	// started is when the provider was dialed, and providerLost reports whether its
	// connection was lost rather than closed.
	started      time.Time
	providerLost func() bool
	stopOnce     sync.Once
	stopping     chan struct{}
	reason       *LiveStop
}

// newTranslationSession returns the state of one session. Parameters: lg logs, m names
// the bound model and its alias, and budget funds the audio.
func newTranslationSession(lg glog.Logger, m *rmeta.Meta, budget realtime.DurationBudget) *translationSession {
	return &translationSession{lg: lg, meter: realtime.NewTranslationMeter(), budget: budget,
		boundModel: m.ActualModelName, originModel: m.OriginModelName, stopping: make(chan struct{})}
}

// Observe meters one provider event before it is delivered. Parameters: message is a
// text frame. Returns: true once the provider confirmed the end of the session.
func (s *translationSession) Observe(message []byte) bool {
	var event struct {
		Type       string `json:"type"`
		Delta      string `json:"delta"`
		Channels   int64  `json:"channels"`
		SampleRate int64  `json:"sample_rate"`
		Session    struct {
			Audio struct {
				Input struct {
					Transcription json.RawMessage `json:"transcription"`
				} `json:"input"`
			} `json:"audio"`
		} `json:"session"`
		Error struct {
			EventID string `json:"event_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(message, &event); err != nil {
		s.lg.Warn("unreadable translation event", zap.String("error", err.Error()))
		return false
	}
	switch event.Type {
	case "session.created", "session.updated":
		var transcription struct {
			Model string `json:"model"`
		}
		raw := event.Session.Audio.Input.Transcription
		known := len(raw) > 0 && json.Unmarshal(raw, &transcription) == nil
		s.meter.Confirm(event.Type == "session.updated", known, transcription.Model)
	case "session.output_audio.delta":
		s.meter.AddOutput(realtime.Base64Bytes(event.Delta), event.Channels, event.SampleRate)
		if err := s.budget.EnsureRecords(s.meter.Records()); err != nil {
			s.Stop(budgetStop(err))
		}
	case "error":
		s.meter.Reject(event.Error.EventID)
	case "session.closed":
		return true
	}
	return false
}

// Attached does nothing: a translation session has one connection. It takes no
// parameters.
func (s *translationSession) Attached() {}

// Detached ends the measurement. A provider that vanished may have translated more audio
// than the gateway received. Parameters: since is the instant from which its events may
// have been missed. Returns: none.
func (s *translationSession) Detached(since time.Time) {
	if s.providerLost() {
		s.meter.Lose(time.Since(s.started), time.Since(since))
		s.lg.Warn("translation provider vanished; the whole session time is charged", zap.Time("missed_since", since.UTC()))
	}
}

// Stop ends the session. Parameters: reason is the gateway's reason, nil when the
// caller ended it; the first call wins. Returns: none.
func (s *translationSession) Stop(reason *LiveStop) {
	s.stopOnce.Do(func() {
		s.reason = reason
		close(s.stopping)
	})
}

// Stopping is closed by the first Stop. It takes no parameters.
func (s *translationSession) Stopping() <-chan struct{} { return s.stopping }

// StopReason returns the gateway's reason once the session is stopping, or nil. It
// takes no parameters.
func (s *translationSession) StopReason() *LiveStop {
	select {
	case <-s.stopping:
		return s.reason
	default:
		return nil
	}
}

// Expiry reports no known end: the provider closes the socket itself when a session
// reaches its limit. It takes no parameters.
func (s *translationSession) Expiry() time.Time { return time.Time{} }

// Acknowledge ignores provider frames: no translation setting is changed sparsely.
// Parameters: message is the frame. Returns: none.
func (s *translationSession) Acknowledge([]byte) {}

// FilterClientEvent admits one caller event. Only the documented events pass, because an
// unknown one could carry audio that is not metered. Parameters: message is the raw text
// frame. Returns: the event to forward, or a LiveControlError that drops the frame.
func (s *translationSession) FilterClientEvent(message []byte) (LiveClientEvent, error) {
	root, err := decodeTranslationObject(message, "event", "type", "audio", "session", "event_id")
	if err != nil {
		return LiveClientEvent{}, err
	}
	var kind string
	if err := json.Unmarshal(root["type"], &kind); err != nil {
		return LiveClientEvent{}, liveRefusal("invalid_event", "translation events require a string type")
	}
	event := LiveClientEvent{Type: kind, Frame: message}
	switch kind {
	case "session.close":
		return event, nil
	case "session.input_audio_buffer.append":
		var audio string
		if err := json.Unmarshal(root["audio"], &audio); err != nil || audio == "" {
			return LiveClientEvent{}, liveRefusal("invalid_event", "audio must be base64-encoded 24 kHz mono PCM16")
		}
		select {
		case <-s.stopping:
			// The pump drops this frame, so it must not be charged.
			return event, nil
		default:
		}
		if err := s.meter.AddInput(realtime.Base64Bytes(audio), s.budget.EnsureRecords); err != nil {
			// The pump forwards nothing to the provider once the session is stopping.
			s.Stop(budgetStop(err))
		}
		return event, nil
	case "session.update":
		event.Frame, err = s.admitUpdate(root)
		return event, err
	default:
		return LiveClientEvent{}, liveRefusal("unsupported_event",
			"translation sessions accept session.update, session.input_audio_buffer.append and session.close")
	}
}

// admitUpdate checks a session.update. The session's type and model stay as routed, its
// audio stays 24 kHz PCM16 because that is what the meter counts, and a source
// transcriber must have a price per second. Parameters: root is the decoded event.
// Returns: the frame to forward, or a LiveControlError.
func (s *translationSession) admitUpdate(root map[string]json.RawMessage) ([]byte, error) {
	session, err := decodeTranslationObject(root["session"], "session", "type", "model", "audio")
	if err != nil {
		return nil, err
	}
	if raw, ok := session["type"]; ok && !isJSONString(raw, "translation") {
		return nil, liveRefusal("invalid_session_type", "session.type must be translation on this endpoint")
	}
	if raw, ok := session["model"]; ok {
		if !isJSONString(raw, s.boundModel) && !isJSONString(raw, s.originModel) {
			return nil, liveRefusal("invalid_model", "session.model cannot be changed; connect with another ?model= instead")
		}
		if err := setLiveMember(session, "model", s.boundModel); err != nil {
			return nil, err
		}
		if err := setLiveMember(root, "session", session); err != nil {
			return nil, err
		}
	}
	names, model, err := s.sourceTranscriber(session["audio"])
	if err != nil {
		return nil, err
	}
	var id string
	if raw, ok := root["event_id"]; ok {
		if err := json.Unmarshal(raw, &id); err != nil {
			return nil, liveRefusal("invalid_event", "event_id must be a string")
		}
	}
	if id == "" {
		// The id links a provider error to the update it refused.
		s.updates++
		id = "oneapi_update_" + strconv.Itoa(s.updates)
		if err := setLiveMember(root, "event_id", id); err != nil {
			return nil, err
		}
	}
	frame, err := json.Marshal(root)
	if err != nil {
		return nil, errors.Wrap(err, "encode translation session.update")
	}
	if !s.meter.Update(id, names, model) {
		return nil, liveRefusal("too_many_updates", "wait for session.updated before sending more updates")
	}
	return frame, nil
}

// sourceTranscriber reads the source transcription setting of an update. Parameters: raw
// is session.audio. Returns: whether the update sets it, the model (empty when it is
// turned off), or a LiveControlError.
func (s *translationSession) sourceTranscriber(raw json.RawMessage) (bool, string, error) {
	if isLiveEmpty(raw) {
		return false, "", nil
	}
	audio, err := decodeTranslationObject(raw, "session.audio", "input")
	if err != nil || isLiveEmpty(audio["input"]) {
		return false, "", err
	}
	input, err := decodeTranslationObject(audio["input"], "session.audio.input", "format", "transcription")
	if err != nil {
		return false, "", err
	}
	if _, ok := input["format"]; ok {
		return false, "", liveRefusal("unsupported_audio_format", "translation audio is always 24 kHz mono PCM16; omit session.audio.input.format")
	}
	setting, ok := input["transcription"]
	if !ok || isLiveEmpty(setting) {
		return ok, "", nil
	}
	transcription, err := decodeTranslationObject(setting, "session.audio.input.transcription", "model")
	if err != nil {
		return false, "", err
	}
	var model string
	if err := json.Unmarshal(transcription["model"], &model); err != nil || model == "" || len(model) > realtime.MaxModelBytes {
		return false, "", liveRefusal("invalid_transcription_model", "session.audio.input.transcription.model must name a model")
	}
	if !s.budget.PricesDuration(model) {
		return false, "", liveRefusal("unpriced_transcription_model",
			"the source transcription model "+strconv.Quote(model)+" has no price per second on this channel; use gpt-realtime-whisper")
	}
	return true, model, nil
}

// decodeTranslationObject decodes one JSON object whose meaning decides a charge.
// Parameters: raw is the value, name labels it and guarded lists the members that must
// be spelled exactly, because a decoder that folds key case would read a variant.
// Returns: the members, or a LiveControlError.
func decodeTranslationObject(raw json.RawMessage, name string, guarded ...string) (map[string]json.RawMessage, error) {
	object, err := decodeLiveObject(raw, name)
	if err != nil {
		return nil, err
	}
	if err := validateWSFrameGuardedKeys(raw, guarded...); err != nil {
		return nil, liveRefusal("ambiguous_parameter", name+" spells a parameter name in a non-standard way")
	}
	return object, nil
}

// isJSONString reports whether raw encodes want. Parameters: raw is a JSON value and want
// the expected string.
func isJSONString(raw json.RawMessage, want string) bool {
	var got string
	return json.Unmarshal(raw, &got) == nil && got == want && want != ""
}
