package controller

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/state"
)

// observeParent keeps the usage of a finished response for the turns that continue it.
// The store cannot resolve every earlier turn: a store=false one is never persisted, and
// one that a failing store refused only later. Parameter event is one provider event.
func (s *responseWSTurns) observeParent(event []byte) {
	if !s.tiered {
		return // settle keeps the receipts of the other models
	}
	var terminal struct {
		Type     string `json:"type"`
		Response struct {
			ID     string          `json:"id"`
			Status string          `json:"status"`
			Usage  json.RawMessage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(event, &terminal) != nil || terminal.Response.ID == "" {
		return
	}
	// Terminal events may omit the status. One that contradicts the event is no receipt.
	kind, ok := strings.CutPrefix(terminal.Type, "response.")
	status := strings.ToLower(strings.TrimSpace(terminal.Response.Status))
	if !ok || (kind != "completed" && kind != "incomplete") || (status != "" && status != kind) {
		return
	}
	// The socket pins the model; the echoed one may be a dated snapshot of it.
	tokens, err := responseTierInheritedTokens(terminal.Response.Usage, true)
	if err != nil {
		tokens = -1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.contexts[terminal.Response.ID]; !exists && len(s.contexts) < maxTrackedWSContexts {
		s.contexts[terminal.Response.ID] = tokens
	}
}

// inheritedTokens returns the input and output tokens of the response a turn continues.
// A stored parent must belong to the owner, channel and model of the socket. Parameters:
// ctx carries the request and parentID is the previous response.
func (s *responseWSTurns) inheritedTokens(ctx context.Context, parentID string) (int, error) {
	s.mu.Lock()
	tokens, known := s.contexts[parentID]
	s.mu.Unlock()
	if known {
		if tokens <= 0 {
			return 0, errors.Wrap(errResponseContinuationUnpriceable, "WebSocket parent receipt has no reliable usage")
		}
		return tokens, nil
	}
	if !state.Enabled() || state.Store() == nil {
		return 0, errors.Wrap(errResponseContinuationUnpriceable, "WebSocket parent storage is unavailable")
	}
	owner := stateOwnerFromMeta(&s.meta)
	if !owner.Valid() {
		return 0, errors.Wrap(errResponseContinuationUnpriceable, "WebSocket continuation owner is unavailable")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	parent, err := state.Store().GetResponse(lookupCtx, owner, parentID)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			return 0, errors.Wrap(errResponseContinuationUnpriceable, "owned WebSocket parent was not found")
		}
		return 0, errors.Wrap(errors.Join(errResponseContinuationStoreUnavailable, err), "load WebSocket parent usage")
	}
	if parent == nil || parent.Owner != owner || parent.Binding == nil {
		return 0, errors.Wrap(errResponseContinuationUnpriceable, "WebSocket parent binding is unavailable")
	}
	switch parent.Status {
	case state.StatusCompleted, state.StatusIncomplete, state.StatusFailed, state.StatusCancelled:
	default:
		return 0, errors.Wrap(errResponseContinuationUnpriceable, "WebSocket parent is not terminal")
	}
	binding := parent.Binding
	if binding.ChannelID != s.meta.ChannelId || binding.APIType != s.meta.APIType ||
		binding.ActualModel != s.meta.ActualModelName || binding.UpstreamResponseID == "" {
		return 0, errors.Wrap(errResponseContinuationUnpriceable, "WebSocket parent pricing identity does not match")
	}
	return responseTierInheritedTokens(parent.Usage, false)
}

// tieredAllowance quotes a turn with the whole context it continues, which decides its
// rates. Parameters: ctx carries the request, frame is the client's frame and tier the
// processing tier it uses. Returns: the allowance, or a refusal of a frame whose cost has
// no reliable bound.
func (s *responseWSTurns) tieredAllowance(ctx context.Context, frame []byte, tier string) (allowance responseWSAllowance, err error) {
	var request openai.ResponseAPIRequest
	if err := common.ValidateUnambiguousJSONRootKeys(frame, request); err != nil {
		return allowance, errors.Wrap(err, "validate WebSocket tiered response.create pricing keys")
	}
	if err := json.Unmarshal(frame, &request); err != nil {
		return allowance, errors.Wrap(err, "decode WebSocket tiered response.create frame")
	}
	name := s.meta.ActualModelName
	request.Model = name
	prompt, err := responseTierAdmissionPromptBudget(&request, getResponseAPIPromptTokens(ctx, &request), s.prices.configs, s.provider, s.meta.StartTime)
	if err != nil {
		return allowance, err
	}
	if request.PreviousResponseId != nil && strings.TrimSpace(*request.PreviousResponseId) != "" {
		inherited, err := s.inheritedTokens(ctx, strings.TrimSpace(*request.PreviousResponseId))
		if err != nil {
			return allowance, err
		}
		if inherited > math.MaxInt-prompt {
			return allowance, errors.New("WebSocket inherited token budget overflows")
		}
		prompt += inherited
	}
	maxOutput := 0
	if request.MaxOutputTokens != nil {
		maxOutput = *request.MaxOutputTokens
	}
	cache, err := decideTierAdmissionCacheWrites(&s.meta, name, json.RawMessage(frame))
	if err != nil {
		return allowance, errors.Wrap(err, "inspect WebSocket tiered cache controls")
	}
	input := s.computeInput(&relaymodel.Usage{PromptTokens: prompt}, tier)
	options := promptCacheContractFor(&s.meta, name).quoteOptions(cache, 0)
	quota, _, err := quotautil.EstimateTierAdmission(input, maxOutput, 0, options)
	if err != nil {
		return allowance, errors.Wrap(err, "quote WebSocket inherited tier allowance")
	}
	if quota < 0 || quota > math.MaxInt64-s.quoted {
		return allowance, errors.New("WebSocket tiered allowance overflows")
	}
	allowance.quota = quota
	if maxOutput == 0 {
		allowance.uncapped = func(output int) int64 {
			plausible, _, err := quotautil.EstimateTierAdmission(input, output, 0, options)
			if err != nil {
				return quota
			}
			return min(plausible, quota)
		}
	}
	return allowance, nil
}

// responseTierInheritedTokens returns the input and output tokens of a parent's usage.
// Parameters: raw is the usage and original reports the provider's own receipt. Only there
// a zero output is a count: stored usage omits zeros, so a missing or zero counter must
// not stand for context that nobody budgeted.
func responseTierInheritedTokens(raw json.RawMessage, original bool) (int, error) {
	var usage struct {
		InputTokens  *int `json:"input_tokens"`
		OutputTokens *int `json:"output_tokens"`
	}
	if len(raw) == 0 {
		return 0, errors.Wrap(errResponseContinuationUnpriceable, "parent usage is unavailable")
	}
	if err := json.Unmarshal(raw, &usage); err != nil {
		return 0, errors.Wrap(errors.Join(errResponseContinuationUnpriceable, err), "decode parent usage")
	}
	if usage.InputTokens == nil || usage.OutputTokens == nil ||
		*usage.InputTokens <= 0 || *usage.OutputTokens < 0 ||
		(!original && *usage.OutputTokens == 0) {
		return 0, errors.Wrap(errResponseContinuationUnpriceable, "parent counters are absent, invalid, or ambiguous zeros")
	}
	if *usage.InputTokens > math.MaxInt-*usage.OutputTokens {
		return 0, errors.New("parent token budget overflows")
	}
	return *usage.InputTokens + *usage.OutputTokens, nil
}
