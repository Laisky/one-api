package gemini

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/realtime"
)

// liveTranscriptLead bounds how long the text of a turn can precede its other frames. In
// observed sessions it was below 0.1 s, and an answer took longer than this to begin.
const liveTranscriptLead = 250 * time.Millisecond

// liveTranscript is the text of an inputTranscription.
type liveTranscript struct {
	Text string `json:"text"`
}

// livePumpState contains only connection-scoped counters shared by the readers.
// It never retains Gin contexts, API keys, transcripts or audio payloads.
type livePumpState struct {
	clientGone atomic.Bool
	inputs     atomic.Int64
	receipted  atomic.Int64
	tools      liveToolState
	coverage   *liveToolCoverage
	spend      *liveSpend
	session    *liveSession
	// avatar tells the video of turns from the idle video of the session. Only the reader
	// of the provider's connection uses it.
	avatar *liveAvatarStream
}

// hasPendingInput reports forwarded client work without a covering receipt.
// Parameters: none. Returns: true for user input or function results that no
// receipt provably covers (see liveToolCoverage).
func (s *livePumpState) hasPendingInput() bool {
	return s.inputs.Load() > s.receipted.Load() || s.coverage.pending()
}

// runLivePump joins both directional readers before exposing billing state.
// Parameters: client/upstream are acknowledged sockets, options bounds work,
// spend funds every forwarded operation and blocking lists the functions the
// provider awaits. Returns: sealed usage. When the caller leaves, the session's time is
// over or the gateway stops, no further input is accepted and late upstream receipts are
// drained for a bounded interval, without replaying input or keeping an unbounded or
// unfunded paid session.
func runLivePump(client, upstream *websocket.Conn, options livePumpOptions, spend *liveSpend, blocking map[string]bool) *model.Usage {
	collector := realtime.NewGeminiLedger()
	session := options.session
	if session == nil {
		session = &liveSession{gate: spend.gate, plan: realtime.NewGeminiToolPlan(false)}
	}
	collector.DeclareTools(session.plan)
	if spend.speech != nil {
		collector.DeclareTranscription()
	}
	spend.useTools(session.plan, collector.HostedUses)
	state := &livePumpState{spend: spend, coverage: newLiveToolCoverage(blocking), session: session, avatar: newLiveAvatarStream(spend.avatar)}
	link := providerlink.New(upstream, options.link)
	clientDone, serverDone := make(chan struct{}), make(chan struct{})
	var serverErr error
	go func() { defer close(clientDone); copyLiveClient(client, upstream, state, options) }()
	go func() {
		defer close(serverDone)
		serverErr = copyLiveServer(link, client, state, collector, options)
	}()
	var pinging sync.WaitGroup
	pinging.Go(func() { link.KeepAlive(serverDone) })
	defer pinging.Wait()
	lifetime := time.NewTimer(options.lifetime)
	defer lifetime.Stop()
	providerEnded := false
	select {
	case <-clientDone:
	case <-serverDone:
		providerEnded = true
	case <-lifetime.C:
		liveClose(client, websocket.CloseNormalClosure, "gemini_live_session_time_limit")
	case <-options.stopping:
		liveClose(client, websocket.CloseGoingAway, "gemini_live_gateway_shutdown")
	}
	state.clientGone.Store(true)
	_ = client.Close()
	if !providerEnded {
		// The caller's direction ends first, so that the provider can prove to have read
		// all of it. The end of the drain also frees a write that is stuck.
		drain := time.AfterFunc(options.drainTimeout, func() { _ = upstream.Close() })
		defer drain.Stop()
		<-clientDone
		link.ProveClose()
		<-serverDone
	}
	_ = upstream.Close()
	<-clientDone
	end, results := liveSessionEnd{orderly: liveOrderly(serverErr), proved: !link.CloseRead().IsZero()}, state.coverage.pending()
	open := state.hasPendingInput()
	switch {
	case spend.speech != nil && collector.Settled():
		if spend.untranscribed(end) {
			_ = collector.MarkIncomplete("Gemini session ended with audio that no receipt counts")
		}
		open = false
	case spend.ended(end, results):
		collector.MissTurn()
		open = true
	case open && spend.trailing(end, collector.Settled(), results):
		_ = collector.MarkIncomplete("Gemini session ended with microphone audio that no turn answered")
		open = false
	}
	usage := liveLedgerUsage(collector.Finish(open))
	_, lost := collector.HostedUses()
	spend.closeTools(lost)
	return usage
}

// copyLiveClient validates client operations before forwarding them. Parameters:
// sockets, state and options describe the session. Returns: none at disconnect
// or protocol error. Client-supplied usage can never enter the billing collector.
func copyLiveClient(client, upstream *websocket.Conn, state *livePumpState, options livePumpOptions) {
	defer state.clientGone.Store(true)
	for {
		kind, data, err := client.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage && kind != websocket.BinaryMessage {
			liveClose(client, websocket.ClosePolicyViolation, "gemini_live_json_required")
			return
		}
		frame, err := prepareLiveClientFrame(data)
		if err == nil && frame.tools != nil {
			err = state.replaceTools(frame)
		}
		if err != nil {
			liveClose(client, websocket.ClosePolicyViolation, liveRefusalReason("gemini_live_invalid_client_frame", err))
			return
		}
		work := frame.work
		data = frame.data
		calls, err := state.tools.accept(data)
		if err != nil {
			liveClose(client, websocket.ClosePolicyViolation, liveRefusalReason("gemini_live_unrequested_tool_response", err))
			return
		}
		toolResponse := calls != nil
		if toolResponse {
			work = false
		}
		// Fund every operation before it can reach the provider: inputs are
		// bounded from the wire, and controls or function results may start a
		// turn that re-bills the context. Unfunded work is never forwarded.
		input, err := estimateLiveClientFrame(data)
		if err == nil && state.spend.speech != nil {
			err = state.spend.admitSpeech(data, input)
		} else if err == nil {
			err = state.spend.admit(input)
		}
		if err != nil {
			liveClose(client, websocket.ClosePolicyViolation, state.spend.refuse(err))
			return
		}
		// Count before the write: a failed write can still have reached Google.
		// This is a pending-evidence marker, not a client-supplied usage amount.
		if work {
			state.inputs.Add(1)
		}
		if toolResponse {
			state.coverage.admit(calls)
		}
		undo := state.spend.asked(data)
		if err := liveWrite(upstream, kind, data, options.writeTimeout); err != nil {
			undo()
			return
		}
	}
}

// replaceTools applies the tools of a contextUpdate before it is forwarded. The new tools
// pass the same checks and the same channel policy as those of the setup. Parameters:
// frame is the update, whose tools are replaced by the validated ones. Returns: a refusal
// that names the tool.
func (s *livePumpState) replaceTools(frame *liveClientFrame) error {
	tools, hosted, err := prepareLiveTools("contextUpdate.tools.tools", frame.tools, s.session.async)
	if err != nil {
		return err
	}
	if err := admitLiveTools(s.session.gate, s.session.plan, hosted); err != nil {
		return err
	}
	s.coverage.redeclare(liveBlockingTools(tools))
	return frame.replaceTools(tools)
}

// liveUpstreamEnd tells the caller why the provider connection ended. Parameters: err ended
// the reads. Returns: the close code and an internal non-secret reason. A provider that
// fell silent is lost, and the caller can start a new session.
func liveUpstreamEnd(err error) (int, string) {
	var closed *websocket.CloseError
	switch {
	case errors.As(err, &closed) && (closed.Code == websocket.CloseNormalClosure || closed.Code == websocket.CloseGoingAway):
		return websocket.CloseNormalClosure, "gemini_live_upstream_closed"
	case providerlink.Lost(err):
		return websocket.CloseTryAgainLater, "gemini_live_upstream_lost"
	}
	return websocket.CloseInternalServerErr, "gemini_live_upstream_closed"
}

// copyLiveServer observes usage before forwarding every upstream frame. Parameters:
// upstream, client, state, collector and options describe the session. Returns: the read
// error when upstream ends, or nil when the gateway stopped reading, such as when
// the bounded receipt ledger fills. It preserves interruption, transcription, tool
// cancellation, goAway and IN_PROGRESS/IDLE native events.
func copyLiveServer(upstream *providerlink.Link, client *websocket.Conn, state *livePumpState, collector *realtime.GeminiLedger, options livePumpOptions) error {
	var turnInputs int64
	turnStarted := false
	// overheard is when a transcription last arrived between two turns.
	var overheard time.Time
	// endedUnreceipted marks a turn that ended without its usage receipt until
	// a late receipt commits it or the next turn's model work starts.
	endedUnreceipted := false
	for {
		kind, data, err := upstream.Read()
		if err != nil {
			if errors.Is(err, websocket.ErrReadLimit) {
				_ = collector.MarkIncomplete("Gemini upstream frame exceeded the message limit")
			}
			if !state.clientGone.Load() {
				code, reason := liveUpstreamEnd(err)
				liveClose(client, code, reason)
			}
			return errors.WithStack(err)
		}
		if kind != websocket.TextMessage && kind != websocket.BinaryMessage {
			_ = collector.MarkIncomplete("Gemini upstream sent a non-JSON frame")
			return nil
		}
		if err := realtime.ValidateGeminiJSON(data); err != nil {
			_ = collector.MarkIncomplete("Gemini upstream sent invalid JSON")
			return nil
		}
		var event struct {
			Usage   json.RawMessage `json:"usageMetadata"`
			Content *struct {
				Model       json.RawMessage `json:"modelTurn"`
				Output      json.RawMessage `json:"outputTranscription"`
				Input       *liveTranscript `json:"inputTranscription"`
				Complete    bool            `json:"turnComplete"`
				Interrupted bool            `json:"interrupted"`
				Status      string          `json:"interactionStatus"`
			} `json:"serverContent"`
			Tool   json.RawMessage `json:"toolCall"`
			Cancel json.RawMessage `json:"toolCallCancellation"`
			Status string          `json:"interactionStatus"`
			Resume json.RawMessage `json:"sessionResumptionUpdate"`
			Handle json.RawMessage `json:"session_resumption_update"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			_ = collector.MarkIncomplete("invalid Gemini server envelope")
			return nil
		}
		video := state.avatar.read(data, state.spend.awaiting())
		if video.idle {
			// The avatar looks on between turns, which is neither work nor charged.
			state.forward(client, kind, data, options.writeTimeout)
			continue
		}
		// Any model work starts a turn. An output transcription can arrive before the
		// model's own frames and then is the turn's boundary, so that it is never late. It can
		// also belong to a finished turn, because Google gives transcriptions no order: after
		// a receipt the text alone starts nothing, and soon no longer counts as the boundary.
		work := event.Usage != nil || event.Tool != nil || (event.Content != nil && event.Content.Model != nil)
		written := int64(0)
		if state.spend.speech != nil && event.Content != nil && event.Content.Input != nil {
			// This model's output is the text of the speech.
			work, written = true, int64(len(event.Content.Input.Text))
		}
		transcribed := event.Content != nil && event.Content.Output != nil
		if !turnStarted && (work || transcribed) {
			if !work || overheard.IsZero() || time.Since(overheard) > liveTranscriptLead {
				turnInputs = state.inputs.Load()
				state.coverage.turnStarted()
			}
			turnStarted = work || len(collector.Ledger.Records) == 0
			if !turnStarted {
				overheard = time.Now()
			}
		}
		if event.Content == nil || event.Content.Model == nil {
			state.spend.notice(data)
		}
		if err := state.tools.observe(data, state.coverage.currentTurn()); err != nil {
			_ = collector.MarkIncomplete("Gemini function protocol limit")
			return nil
		}
		if event.Cancel != nil || (event.Content != nil && event.Content.Interrupted) {
			state.coverage.interrupt()
		}
		if event.Content != nil && event.Content.Model != nil && video.spoke {
			state.coverage.modelOutput()
		}
		if endedUnreceipted && (event.Tool != nil || (event.Content != nil && event.Content.Model != nil)) {
			// The previous turn ended without usage and this frame starts the
			// next one: its incurred work must survive the next turn's receipt.
			state.spend.rolloverUnreceiptedTurn()
			endedUnreceipted = false
		}
		awaitingReceipt := collector.AwaitingReceipt()
		before := len(collector.Ledger.Records)
		meterErr := collector.Observe(data)
		if len(collector.Ledger.Records) > before {
			endedUnreceipted = false
		} else if !awaitingReceipt && collector.AwaitingReceipt() {
			endedUnreceipted = true
		}
		if len(collector.Ledger.Records) > before {
			state.receipted.Store(turnInputs)
			state.coverage.receipted()
			state.coverage.turnEnded()
			state.avatar.end()
			turnStarted, overheard = false, time.Time{}
		} else if event.Status == "IDLE" || (event.Content != nil && (event.Content.Complete || event.Content.Status == "IDLE")) {
			// The turn ended before its receipt: results for its calls that
			// arrive from now on can only be consumed by a later turn.
			state.coverage.turnEnded()
			if collector.AwaitingReceipt() {
				state.avatar.end()
			}
		}
		// Stop paid generation that the reservation no longer covers. The frame
		// is withheld; already committed receipts stay authoritative.
		modelWork := work || transcribed && turnStarted
		output := liveServerOutput(data, state.avatar != nil).Add(video.output).Add(realtime.Estimate{OutputText: written})
		record := func() error { return state.spend.record(output, modelWork, collector.Ledger.Records[before:]) }
		if state.spend.speech != nil {
			record = func() error { return state.spend.recordSpeech(written, collector.Ledger.Records[before:]) }
		}
		if err := record(); err != nil {
			if meterErr != nil {
				_ = collector.MarkIncomplete("Gemini metering stopped the session")
			}
			if !state.clientGone.Load() {
				liveClose(client, websocket.ClosePolicyViolation, liveSpendCloseReason(err))
			}
			return nil
		}
		if !state.clientGone.Load() {
			if event.Resume != nil || event.Handle != nil {
				data = state.session.resume.rewrite(data, state.spend.conversation())
			}
			state.forward(client, kind, data, options.writeTimeout)
		}
		if meterErr != nil {
			_ = collector.MarkIncomplete("Gemini metering stopped the session")
			liveClose(client, websocket.ClosePolicyViolation, "gemini_live_billing_capacity")
			return nil
		}
		// A lost downstream keeps draining until the upstream closes or the
		// bounded drain ends: a generation the provider starts for work that a
		// receipt seemed to cover is still observed and billed, never cut off.
	}
}

// forward sends one provider frame to the caller. Parameters: client is the caller's socket,
// kind and data are the frame and timeout bounds the write. Returns: none; a caller that
// cannot be reached is gone.
func (s *livePumpState) forward(client *websocket.Conn, kind int, data []byte, timeout time.Duration) {
	if s.clientGone.Load() {
		return
	}
	if err := liveWrite(client, kind, data, timeout); err != nil {
		s.clientGone.Store(true)
		_ = client.Close()
	}
}
