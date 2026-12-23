package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/state"
)

// ctxPendingStateCommit stashes the pre-hydration snapshot needed to commit a
// gateway response node at render time. It must be captured BEFORE hydration so
// the stored input items are the current turn's incremental input, not the
// hydrated full transcript (which would double-count on the next chain walk).
const ctxPendingStateCommit = "response_state_pending_commit"

// pendingStateCommit is the snapshot captured before hydration.
type pendingStateCommit struct {
	owner        state.OwnerScope
	inputItems   []state.ItemEnvelope
	instructions *string
	// parentID is the response the turn continues. A commit follows only on a request
	// whose parent the store has resolved, so an id of any shape is a stored one.
	parentID       string
	conversationID string
	storeMode      bool
	requestedModel string
	binding        state.ProviderBinding
	requestID      string
}

// capturePendingStateCommit records the information needed to commit a response
// node later. It is a no-op when the feature is inactive. store defaults to true
// when omitted (R6/A05).
func capturePendingStateCommit(c *gin.Context, meta *metalib.Meta, req *openai.ResponseAPIRequest) {
	if !responseStateActive(meta) || req == nil {
		return
	}
	owner := stateOwnerFromMeta(meta)
	if !owner.Valid() {
		return
	}

	prevID := ""
	if req.PreviousResponseId != nil {
		prevID = strings.TrimSpace(*req.PreviousResponseId)
	}

	c.Set(ctxPendingStateCommit, &pendingStateCommit{
		owner:          owner,
		inputItems:     inputItemsToEnvelopes(req.Input),
		instructions:   req.Instructions,
		parentID:       prevID,
		conversationID: req.Conversation.ConversationID(),
		storeMode:      req.Store == nil || *req.Store,
		requestedModel: req.Model,
		binding: state.ProviderBinding{
			ChannelID:   meta.ChannelId,
			APIType:     meta.APIType,
			ActualModel: meta.ActualModelName,
		},
		requestID: c.GetString(ctxkey.RequestId),
	})
}

// pendingCommitFromContext returns the captured commit snapshot, if any.
func pendingCommitFromContext(c *gin.Context) *pendingStateCommit {
	if v, ok := c.Get(ctxPendingStateCommit); ok {
		if commit, ok := v.(*pendingStateCommit); ok {
			return commit
		}
	}
	return nil
}

// inputItemsToEnvelopes converts the incremental input of a turn for the state store.
// Parameters: input is the input as decoded. Returns: one envelope for each item that can
// be encoded.
func inputItemsToEnvelopes(input openai.ResponseAPIInput) []state.ItemEnvelope {
	items := make([]state.ItemEnvelope, 0, len(input))
	for _, raw := range input {
		env, err := inputItemToEnvelope(raw)
		if err != nil {
			continue
		}
		items = append(items, env)
	}
	return items
}

// inputItemToEnvelope builds a lossless envelope from a Response API input item,
// which is either a bare string (a user message) or a typed object.
func inputItemToEnvelope(item any) (state.ItemEnvelope, error) {
	switch v := item.(type) {
	case string:
		return state.NewStringInputEnvelope(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return state.ItemEnvelope{}, errors.Wrap(err, "marshal input item")
		}
		return state.NewItemEnvelope(raw, "client")
	}
}

// conversation returns the conversation the turn belongs to in the shape of a Response
// object, or nil.
func (p *pendingStateCommit) conversation() *openai.ResponseAPIConversation {
	if p.conversationID == "" {
		return nil
	}
	return &openai.ResponseAPIConversation{Id: p.conversationID}
}

// storeBuffered stores a complete response and gives it and its output items their gateway
// IDs. Without storage, by request or because the store failed, the client still gets the
// response with its synthetic ID, and the usage is billed all the same.
func (p *pendingStateCommit) storeBuffered(c *gin.Context, response *openai.ResponseAPIResponse) {
	response.Store = &p.storeMode
	response.Conversation = p.conversation()
	if !state.Enabled() || state.Store() == nil {
		return
	}
	if !p.storeMode {
		metrics.RecordStateEvent(metrics.StateCategoryCommit, metrics.StateOutcomeNoStore)
		return
	}
	output := slices.Clone(response.Output)
	envelopes := outputItemsToEnvelopes(output, true)
	gatewayID, err := state.NewResponseID()
	if err != nil {
		gmw.GetLogger(c).Error("mint gateway response id failed", zap.Error(err))
		return
	}
	if stored := p.store(c, gatewayID, envelopes, response, "commit fallback response state failed; returning synthetic id"); stored != "" {
		response.Id, response.Output = stored, output
	}
}

// storeStreamed stores a streamed response under the gateway ID its events carried. It
// returns whether the response is stored.
func (p *pendingStateCommit) storeStreamed(c *gin.Context, response *openai.ResponseAPIResponse) bool {
	return p.store(c, response.Id, outputItemsToEnvelopes(response.Output, false), response, "commit streamed response state failed") != ""
}

// store commits the finished turn under gatewayID and appends it to its conversation. The
// request ID makes the commit idempotent. Parameters: output is the output of the turn,
// response its status and usage and failure the log message for a failed commit. Returns:
// the ID of the stored response, empty when it is not stored.
func (p *pendingStateCommit) store(c *gin.Context, gatewayID string, output []state.ItemEnvelope, response *openai.ResponseAPIResponse, failure string) string {
	if !state.Enabled() || state.Store() == nil {
		return ""
	}
	lg := gmw.GetLogger(c)
	record := newResponseRecord(p.owner, p.binding, response, output)
	record.GatewayResponseID = gatewayID
	record.RequestedModel = p.requestedModel
	record.ParentResponseID = p.parentID
	record.ConversationID = p.conversationID
	record.InputItems = p.inputItems
	record.Instructions = p.instructions

	stored, err := commitStateRecord(detachedCommitContext(c), lg, record, p.requestID)
	if err != nil {
		lg.Error(failure, zap.Error(err), zap.String("request_id", p.requestID))
		return ""
	}
	return stored.GatewayResponseID
}

// commitStateRecord stores a finished turn and appends it to its conversation, if it has
// one. Parameters: ctx bounds the commit, lg reports a failed append, record is the turn
// and key makes the commit idempotent. Returns: the stored record, or the error of the
// store.
func commitStateRecord(ctx context.Context, lg glog.Logger, record *state.ResponseStateRecord, key string) (*state.ResponseStateRecord, error) {
	stored, err := state.Store().CreateResponse(ctx, record, key)
	if err != nil {
		metrics.RecordStateEvent(metrics.StateCategoryCommit, metrics.StateOutcomeCommitFailed)
		return nil, errors.WithStack(err)
	}
	metrics.RecordStateEvent(metrics.StateCategoryCommit, metrics.StateOutcomeCommitted)
	if record.ConversationID != "" {
		if _, err := state.Store().AppendConversationItems(ctx, record.Owner, record.ConversationID, state.AnyVersion, slices.Concat(record.InputItems, record.OutputItems), key); err != nil {
			lg.Warn("append conversation items failed", zap.Error(err), zap.String("conversation_fingerprint", fingerprintID(record.ConversationID)))
		}
	}
	return stored, nil
}

// outputItemsToEnvelopes converts output items for the state store, except those that
// cannot be encoded. With stamp, each converted item gets its gateway item ID.
func outputItemsToEnvelopes(output []openai.OutputItem, stamp bool) []state.ItemEnvelope {
	envelopes := make([]state.ItemEnvelope, 0, len(output))
	for i := range output {
		raw, err := json.Marshal(output[i])
		if err != nil {
			continue
		}
		envelope, err := state.NewItemEnvelope(raw, "openai")
		if err != nil {
			continue
		}
		if stamp {
			output[i].Id = envelope.GatewayItemID
			if stamped, err := json.Marshal(output[i]); err == nil {
				envelope.Raw = stamped
			}
		}
		envelopes = append(envelopes, envelope)
	}
	return envelopes
}

// newResponseRecord returns the record of a finished response for the state store.
// Parameters: owner is the wallet it belongs to, binding the upstream that answered,
// response its status, model and usage and output its converted output.
func newResponseRecord(owner state.OwnerScope, binding state.ProviderBinding, response *openai.ResponseAPIResponse, output []state.ItemEnvelope) *state.ResponseStateRecord {
	var usage json.RawMessage
	if response.Usage != nil {
		if encoded, err := json.Marshal(response.Usage); err == nil {
			usage = encoded
		}
	}
	now := time.Now()
	return &state.ResponseStateRecord{
		GatewayResponseID: response.Id,
		Owner:             owner,
		CreatedAt:         now.Unix(),
		Status:            response.Status,
		RequestedModel:    response.Model,
		StoreMode:         true,
		OutputItems:       output,
		Usage:             usage,
		CompletionStatus:  response.Status,
		Binding:           &binding,
		ExpiresAt:         now.Add(state.ResponseTTLFromConfig()).Unix(),
	}
}

// detachedCommitContext returns a non-cancelled context for a state commit so a
// client disconnect after upstream completion does not abort the commit (STR07).
//
// Safe ONLY while state commits run synchronously inside the request handler (as
// they do today): it derives from the live request context. Before ever moving a
// commit into a goroutine that outlives the handler, switch to the relayctx.Detach
// helpers (as the deferred billing path does), so the goroutine never retains a
// recycled *gin.Context (ST-023).
func detachedCommitContext(c *gin.Context) context.Context {
	return context.WithoutCancel(gmw.Ctx(c))
}

// fingerprintID returns a short, non-reversible fingerprint of an identifier for
// logs and traces. Raw upstream provider IDs must never appear in logs (OBS07);
// the fingerprint keeps entries correlatable without exposing the provider id.
func fingerprintID(id string) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:6])
}

// providerResponseRecord describes a finished response of a native provider for the state
// store. The provider keeps the response as well, so the record has its id, and its binding
// lets the same channel continue it with nothing but new input. Parameters: owner is the
// wallet it belongs to, binding the channel that answered and response the provider's
// response. Returns: the record, without anything about the request.
func providerResponseRecord(owner state.OwnerScope, binding state.ProviderBinding, response *openai.ResponseAPIResponse) *state.ResponseStateRecord {
	binding.UpstreamResponseID = response.Id
	record := newResponseRecord(owner, binding, response, outputItemsToEnvelopes(response.Output, false))
	if record.Status == "" {
		record.Status, record.CompletionStatus = state.StatusCompleted, state.StatusCompleted
	}
	return record
}
