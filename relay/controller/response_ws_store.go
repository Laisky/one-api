package controller

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/state"
)

const (
	// responseWSStoreTurnLimit is how long a slow store can delay the last event of a turn.
	responseWSStoreTurnLimit = 2 * time.Second
	// responseWSStoreEndLimit is how long a slow store can delay the billing of a session.
	responseWSStoreEndLimit = 5 * time.Second
)

// responseWSStore keeps the finished responses of a Responses WebSocket in the state store,
// each one before the caller receives its last event, so that another connection or an HTTP
// request can continue it at once. Each record is keyed by the provider's response id and
// holds what its turn was asked, so that another provider can continue it too. A store that
// fails harms no turn: the response is stored with a later one or when the session ends.
//
// The client reader calls admit; the upstream reader calls answered and keep; finish runs
// after both have drained. A nil responseWSStore keeps nothing.
type responseWSStore struct {
	// ctx is free of the gin context and survives the caller.
	ctx     context.Context
	store   state.ResponseStateStore
	owner   state.OwnerScope
	binding state.ProviderBinding
	// limit bounds held, the bytes of the requests that wait for their answer or for the
	// store. A request above it is not remembered.
	limit int

	mu       sync.Mutex
	held     int
	admitted int64
	requests map[int64][]byte

	// answer is the last finished turn. Its response is kept next, if the provider stores it.
	answer struct {
		id      string
		request []byte
	}
	unstored []responseWSUnstored
}

// responseWSUnstored is a record that the store has not accepted yet.
type responseWSUnstored struct {
	record *state.ResponseStateRecord
	// size is what the record adds to the held bytes.
	size int
}

// newResponseWSStore returns the store of one session, nil when the gateway keeps no state
// for its owner and channel. Parameters: c is the handshake request, which is read only
// here, and meta its attempt.
func newResponseWSStore(c *gin.Context, meta *metalib.Meta) *responseWSStore {
	if !responseStateActive(meta) || !stateOwnerFromMeta(meta).Valid() {
		return nil
	}
	return &responseWSStore{ctx: relayctx.Detach(c), store: state.Store(), owner: stateOwnerFromMeta(meta), requests: map[int64][]byte{},
		binding: state.ProviderBinding{ChannelID: meta.ChannelId, APIType: meta.APIType, ActualModel: meta.ActualModelName},
		limit:   max(state.LimitsFromConfig().MaxRecordBytes, state.DefaultLimits().MaxRecordBytes)}
}

// admit remembers what a turn asks until it is answered. It is called once for every
// response.create that is about to be dispatched, in their order. Parameters: frame is the
// caller's event, which nobody changes any more.
func (s *responseWSStore) admit(frame []byte) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admitted++
	if s.held+len(frame) <= s.limit {
		s.requests[s.admitted] = frame
		s.held += len(frame)
	}
}

// answered takes what a finished turn has asked. Parameters: outcome is reported by the
// proxy before it reports the response itself.
func (s *responseWSStore) answered(outcome openai.ResponseAPIWSTurnOutcome) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The previous turn still has its request if the provider does not store its response.
	s.held -= len(s.answer.request)
	s.answer.id, s.answer.request = outcome.ResponseID, s.requests[outcome.Turn]
	delete(s.requests, outcome.Turn)
}

// keep stores a finished response and those that the store has refused before. Parameters:
// response is one that the provider stores as well.
func (s *responseWSStore) keep(response *openai.ResponseAPIResponse) {
	if s == nil || response == nil || response.Id == "" {
		return
	}
	if openai.IsResponseStatusNonTerminal(response.Status) {
		// A completion event that still reports unfinished work must not become a
		// continuation binding (#483).
		gmw.GetLogger(s.ctx).Warn("skipping gateway state commit for non-terminal websocket response",
			zap.String("status", response.Status), zap.String("response_id", response.Id))
		return
	}
	var request []byte
	if s.answer.id == response.Id {
		request = s.answer.request
	}
	record := s.record(response, request)
	if record == nil {
		return
	}
	if request != nil {
		s.answer.request = nil
	}
	s.unstored = append(s.unstored, responseWSUnstored{record: record, size: len(request)})
	s.flush(responseWSStoreTurnLimit)
}

// record describes a finished turn. Parameters: response is the provider's response and
// request the event it answers, nil when that is not known. Returns: the record, nil when
// the caller has asked not to store the response.
func (s *responseWSStore) record(response *openai.ResponseAPIResponse, request []byte) *state.ResponseStateRecord {
	record := providerResponseRecord(s.owner, s.binding, response)
	if request == nil {
		return record
	}
	var turn struct {
		Input        openai.ResponseAPIInput `json:"input"`
		Instructions *string                 `json:"instructions"`
		Previous     string                  `json:"previous_response_id"`
		Store        *bool                   `json:"store"`
	}
	if err := json.Unmarshal(request, &turn); err != nil {
		gmw.GetLogger(s.ctx).Debug("store a WebSocket response without its request", zap.Error(err))
		return record
	}
	if turn.Store != nil && !*turn.Store {
		return nil
	}
	record.InputItems = inputItemsToEnvelopes(turn.Input)
	record.Instructions, record.ParentResponseID = turn.Instructions, strings.TrimSpace(turn.Previous)
	return record
}

// flush stores what is not stored yet, the newest response first, because it is the one
// that a caller continues next. It stops at the first one that the store cannot take now.
// Parameters: limit bounds the time it takes.
func (s *responseWSStore) flush(limit time.Duration) {
	ctx, cancel := context.WithTimeout(s.ctx, limit)
	defer cancel()
	for len(s.unstored) > 0 {
		last := len(s.unstored) - 1
		record := s.unstored[last].record
		// The key makes a write that is repeated harmless (WS04, S05).
		_, err := s.store.CreateResponse(ctx, record, record.GatewayResponseID)
		if errors.Is(err, state.ErrLimitExceeded) && len(record.InputItems) > 0 {
			// Its own channel can continue a response without its request.
			record.InputItems = nil
			continue
		}
		if err != nil {
			metrics.RecordStateEvent(metrics.StateCategoryCommit, metrics.StateOutcomeCommitFailed)
			// The id of the provider appears only as a fingerprint in the logs (OBS07).
			gmw.GetLogger(s.ctx).Warn("commit websocket observed response failed", zap.Error(err),
				zap.String("upstream_response_fp", fingerprintID(record.GatewayResponseID)), zap.Int("unstored", last+1))
			if !errors.Is(err, state.ErrLimitExceeded) {
				return
			}
		} else {
			metrics.RecordStateEvent(metrics.StateCategoryCommit, metrics.StateOutcomeCommitted)
		}
		s.mu.Lock()
		s.held -= s.unstored[last].size
		s.mu.Unlock()
		s.unstored = s.unstored[:last]
	}
}

// finish stores the responses that no earlier attempt could. The caller has left, so this
// delays only the billing of the session.
func (s *responseWSStore) finish() {
	if s != nil {
		s.flush(responseWSStoreEndLimit)
	}
}
