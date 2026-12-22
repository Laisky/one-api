package openai

import (
	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/gorilla/websocket"

	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/realtime"
)

// meteredRealtimePump forwards an OpenAI session and returns server-only billing
// receipts after both pumps stop. Non-OpenAI providers retain the legacy pump.
// An idle session returns an explicit empty ledger, not an estimated token bill.
func meteredRealtimePump(client, upstream *websocket.Conn, lg glog.Logger, boundModel, originModel string, transcription bool) *rmodel.Usage {
	return controlledRealtimePump(client, upstream, lg, boundModel, originModel, transcription, RealtimeSessionControl{})
}

// controlledRealtimePump is meteredRealtimePump under the controller's session control.
// A budget marks a session billed by audio duration: its audio is funded before it is
// forwarded, and audio without a receipt is added to the ledger as an estimate.
// Parameters: client and upstream are the open connections, lg logs, boundModel and
// originModel name the bound model and its alias, transcription is the handshake intent
// and control the shutdown signal and budget. Returns: the ledger after both directions
// ended.
func controlledRealtimePump(client, upstream *websocket.Conn, lg glog.Logger, boundModel, originModel string, transcription bool, control RealtimeSessionControl) *rmodel.Usage {
	ledger := realtime.NewLedger()
	var meter *realtime.TranscriptionMeter
	var tracker *realtime.ResponseTracker
	if control.Budget == nil {
		tracker = realtime.NewResponseTracker(transcription)
	}
	relay := newRealtimeRelay(client, upstream, lg, control, tracker)
	relay.observe = ledger.Observe
	relay.forward = func(admit realtimeAdmission) error {
		return copyRealtimeClientToUpstream(client, upstream, relay.writer, true, boundModel, originModel, transcription, admit)
	}
	if control.Budget != nil {
		meter = realtime.NewTranscriptionMeter(boundModel)
		relay.observe = func(message []byte) error {
			err := ledger.Observe(message)
			meter.ObserveServer(message, ledger)
			return err
		}
		relay.forward = func(realtimeAdmission) error {
			return copyRealtimeClientToUpstream(client, upstream, relay.writer, true, boundModel, originModel, transcription,
				func(message []byte) ([]byte, func(), error) {
					if err := validateWSFrameGuardedKeys(message, "type", "audio", "session"); err != nil {
						return nil, nil, errors.Wrap(realtime.ErrInvalidUsage, err.Error())
					}
					return message, func() {}, meter.ObserveClient(message, control.Budget.EnsureRecords)
				})
		}
	}
	// The ledger counts the acknowledged responses itself.
	ledger.Unacknowledged = relay.run(control.Stopping).Unacknowledged
	ledger.Finish()
	if meter != nil {
		meter.Finish(ledger)
	}
	return RealtimeLedgerUsage(ledger)
}

// copyMeteredRealtimeUpstream observes only upstream text frames, before delivery
// to the client. Recoverable accounting errors do not block valid frames. At the
// ledger limit the boundary receipt is preserved and forwarded, then the session
// is closed instead of forwarding more work that the bounded meter cannot retain.
// A provider that falls silent or vanishes ends the session, and the caller is told.
// Parameters: src is the watched provider connection, dst the caller and observe meters
// one frame. Returns: why the direction ended: the provider's close frame, the loss of
// its connection, errRealtimeCallerGone after a failed delivery, or an error of observe
// that ends the session.
func copyMeteredRealtimeUpstream(src *providerlink.Link, dst *realtimeClient, observe func([]byte) error) error {
	for {
		kind, message, err := src.Read()
		if err != nil {
			if errors.Is(err, errRealtimeDrained) {
				return err
			}
			var closeErr *websocket.CloseError
			if providerLeft(err) && errors.As(err, &closeErr) {
				dst.close(closeErr.Code, closeErr.Text)
				return err
			}
			dst.sendError(providerLostCode, providerLostText)
			dst.close(websocket.CloseTryAgainLater, providerLostCode)
			return err
		}
		var accountingErr error
		if kind == websocket.TextMessage {
			accountingErr = observe(message)
		}
		if err := dst.WriteMessage(kind, message); err != nil {
			return errors.Wrap(errRealtimeCallerGone, err.Error())
		}
		if errors.Is(accountingErr, realtime.ErrLedgerLimit) {
			dst.close(websocket.ClosePolicyViolation, realtimeCapacityCode)
			return accountingErr
		}
		if errors.Is(accountingErr, errRealtimeDrained) {
			return accountingErr
		}
	}
}

// RealtimeLedgerUsage builds legacy log counters without flattening the billing
// evidence. It is called once, after the ledger's single writer has terminated.
func RealtimeLedgerUsage(ledger *realtime.Ledger) *rmodel.Usage {
	u := &rmodel.Usage{Realtime: ledger, PromptTokens: int(ledger.InputTokens),
		CompletionTokens: int(ledger.OutputTokens), TotalTokens: int(ledger.InputTokens + ledger.OutputTokens)}
	if len(ledger.Records) == 0 {
		return u
	}
	u.PromptTokensDetails = &rmodel.UsagePromptTokensDetails{CachedTokensDetails: &rmodel.UsageCachedTokensDetails{}}
	u.CompletionTokensDetails = &rmodel.UsageCompletionTokensDetails{}
	for _, record := range ledger.Records {
		t := record.Tokens
		p, o := u.PromptTokensDetails, u.CompletionTokensDetails
		p.TextTokens += int(t.Text)
		p.AudioTokens += int(t.Audio)
		p.ImageTokens += int(t.Image)
		p.CachedTokens += int(t.CachedText + t.CachedAudio + t.CachedImage + t.CachedUnallocated)
		p.CachedTokensDetails.TextTokens += int(t.CachedText)
		p.CachedTokensDetails.AudioTokens += int(t.CachedAudio)
		p.CachedTokensDetails.ImageTokens += int(t.CachedImage)
		o.TextTokens += int(t.OutputText)
		o.AudioTokens += int(t.OutputAudio)
	}
	return u
}
