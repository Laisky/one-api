package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// maxTrackedWSContexts bounds the response sizes one socket remembers.
const maxTrackedWSContexts = 1024

// responseWSControls is the part of a response.create frame that decides its
// price. Input is read only for its size, so it is not part of this view.
type responseWSControls struct {
	PreviousResponseID *string         `json:"previous_response_id"`
	MaxOutputTokens    *int            `json:"max_output_tokens"`
	ServiceTier        *string         `json:"service_tier"`
	PromptCacheOptions json.RawMessage `json:"prompt_cache_options"`
}

// responseWSAllowance is the quota a dispatched turn may cost.
type responseWSAllowance struct {
	quota int64
	// tier is the service tier the turn asks for.
	tier string
	// uncapped prices the turn for a given output. It is set when the client set no
	// output cap, so quota covers either the model's maximum or no output at all.
	uncapped func(output int) int64
	// controls are the turn's output and reasoning controls and started is the time
	// of its dispatch. Both bound the output of a turn that never reports usage.
	controls outputControls
	started  time.Time
}

// responseWSTurns funds each turn of a Responses WebSocket before it is
// dispatched, frees what a finished turn did not use, and prices the turns that
// never report usage. The client reader calls quote, accept and prepare; the
// upstream reader calls observe and settle; finish runs after both have drained.
type responseWSTurns struct {
	tier *responseWSTierFunding
	// handshake is the hold the socket opened with.
	handshake int64
	// receiptOnly disables flat funding and turn estimates for providers whose
	// tool receipts are settled against the whole reservation.
	receiptOnly bool
	// admitted is the allowance of the frame between quote and prepare.
	admitted responseWSAllowance

	mu       sync.Mutex
	prepared int64
	open     map[int64]responseWSAllowance
	// adjust is the pending change of committed funds: the charge of each finished
	// turn less its allowance.
	adjust int64
	// charged is the price of all finished turns and measured their number.
	charged  int64
	measured int
	// contexts maps response IDs of this socket to their input and output tokens.
	contexts map[string]int
	output   strings.Builder
	// rawReasoning reports that output holds the reasoning text itself.
	rawReasoning bool
}

// newResponseWSTurns captures the prices of one socket. Parameters: c is the
// handshake request, meta its attempt and handshakeHold the quota already held.
// Returns: the turn accounting, which reads c only here.
func newResponseWSTurns(c *gin.Context, meta *metalib.Meta, handshakeHold int64) *responseWSTurns {
	return &responseWSTurns{tier: newResponseWSTierFunding(c, meta, handshakeHold), handshake: handshakeHold,
		open: map[int64]responseWSAllowance{}, contexts: map[string]int{}}
}

// controlledCreate applies the priced request controls of a response.create frame:
// it states the processing tier and forwards only prompt-cache controls whose
// writes the gateway meters. Parameters: frame is the frame. Returns: the frame to
// dispatch, its decoded controls, the stated tier (empty for none), and a client
// refusal for an ambiguous frame or a control without a price.
func (s *responseWSTurns) controlledCreate(frame []byte) ([]byte, responseWSControls, string, error) {
	var controls responseWSControls
	if err := common.ValidateUnambiguousJSONRootKeys(frame, controls); err != nil {
		return nil, controls, "", errors.Wrap(err, "validate response.create pricing keys")
	}
	if err := json.Unmarshal(frame, &controls); err != nil {
		return nil, controls, "", errors.Wrap(err, "decode response.create pricing controls")
	}
	meta := &s.tier.meta
	tier, err := openai.ResolveResponseServiceTier(meta.ChannelType, meta.ActualModelName, s.tier.tariff, controls.ServiceTier)
	if err != nil {
		return nil, controls, "", errors.Wrap(err, "admit service tier")
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(frame, &root); err != nil {
		return nil, controls, "", errors.Wrap(err, "decode response.create frame")
	}
	if err := refuseWSModelChoice(root); err != nil {
		return nil, controls, "", err
	}
	var stated *string
	if tier != "" {
		stated = &tier
	}
	_, clientStated := root[serviceTierRootKey]
	tierChanged, err := syncResponseServiceTier(root, stated)
	if err != nil {
		return nil, controls, "", err
	}
	cacheChanged, err := normalizeNativeOpenAIControls(root, meta.ActualModelName, meta.ChannelType)
	if err != nil {
		return nil, controls, "", err
	}
	if !tierChanged && !cacheChanged {
		return frame, controls, tier, nil
	}
	if !cacheChanged && !clientStated {
		// Only the tier is added, so every byte the client sent is kept.
		member := append([]byte(`{"`+serviceTierRootKey+`":`), root[serviceTierRootKey]...)
		return append(append(member, ','), frame[bytes.IndexByte(frame, '{')+1:]...), controls, tier, nil
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return nil, controls, "", errors.Wrap(err, "encode response.create frame")
	}
	return encoded, controls, tier, nil
}

// quote prices the upper bound of one frame before it is dispatched, without side
// effects on the balance. Parameters: ctx carries the request, frame is the
// client's frame, and receiptOnly reports a provider without turn estimates.
// Returns: the extra hold the frame needs and its whole allowance, or a refusal.
func (s *responseWSTurns) quote(ctx context.Context, frame []byte, receiptOnly bool) (int64, int64, error) {
	s.mu.Lock()
	s.tier.quoted = max(s.tier.quoted+s.adjust, 0)
	s.adjust = 0
	s.receiptOnly = receiptOnly
	s.mu.Unlock()
	s.admitted = responseWSAllowance{}
	var event struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(frame, &event); err != nil {
		return 0, 0, errors.Wrap(err, "decode WebSocket event type")
	}
	if event.Type != "response.create" {
		return 0, 0, nil
	}
	_, controls, tier, err := s.controlledCreate(frame)
	if err != nil {
		return 0, 0, err
	}
	s.admitted.tier = tier
	s.admitted.controls = readOutputControls(json.RawMessage(frame))
	if s.tier.enabled {
		added, quote, err := s.tier.additionalQuote(ctx, frame)
		if err != nil {
			return 0, 0, err
		}
		s.admitted.quota, s.admitted.uncapped = quote, s.tier.uncapped
		return added, quote, nil
	}
	if receiptOnly || s.tier.groupRatio == 0 {
		return 0, 0, nil
	}
	allowance, err := s.flatAllowance(ctx, frame, controls, tier)
	if err != nil {
		return 0, 0, err
	}
	if allowance.quota > math.MaxInt64-s.tier.quoted {
		return 0, 0, errors.New("WebSocket turn allowances overflow")
	}
	s.admitted = allowance
	return max(s.tier.quoted+allowance.quota-s.tier.reserved, 0), allowance.quota, nil
}

// flatAllowance quotes a turn of a model without context tiers or metered cache
// writes by the same rule as an HTTP request, plus the context it continues.
// Parameters: ctx carries the request, frame is the client's frame, controls its
// decoded controls and tier the processing tier it uses. Returns: the allowance,
// or an error when it cannot be represented.
func (s *responseWSTurns) flatAllowance(ctx context.Context, frame []byte, controls responseWSControls, tier string) (responseWSAllowance, error) {
	f := s.tier
	name := f.meta.ActualModelName
	var request openai.ResponseAPIRequest
	prompt := 0
	if err := json.Unmarshal(frame, &request); err != nil {
		// A provider option the gateway does not model must not refuse the turn.
		gmw.GetLogger(ctx).Debug("size a WebSocket turn by its whole frame", zap.Error(err), zap.Int("frame_bytes", len(frame)))
		prompt = openai.CountTokenText(string(frame), name)
	} else {
		request.Model = name
		prompt = getResponseAPIPromptTokens(ctx, &request)
	}
	if controls.PreviousResponseID != nil {
		if parent := strings.TrimSpace(*controls.PreviousResponseID); parent != "" {
			prompt += s.inheritedTokens(ctx, parent)
		}
	}
	allowance := responseWSAllowance{tier: tier, controls: s.admitted.controls}
	var limit *int
	if controls.MaxOutputTokens != nil && *controls.MaxOutputTokens > 0 {
		limit = controls.MaxOutputTokens
	}
	input := f.modelRatio * f.groupRatio
	output := input * pricing.ResolveCompletionRatioAt(name, f.configs, f.completionRatios, f.provider, f.meta.StartTime)
	quota := calculateResponseAPIPreconsumeQuota(prompt, limit, input, quotautil.FlatAdmissionPromptRate(input, f.groupRatio, f.tariff), output, false)
	if quota < 0 {
		return responseWSAllowance{}, errors.New("WebSocket turn quote exceeds quota range")
	}
	allowance.quota = scaleProcessingQuote(quota, quotautil.ProcessingAdmissionFactor(s.computeInput(nil, tier)))
	if limit == nil {
		allowance.uncapped = func(output int) int64 {
			return saturatingQuotaAdd(allowance.quota, s.price(relaymodel.UsageReceipt{CompletionTokens: output, ServiceTier: tier}).TotalQuota)
		}
	}
	return allowance, nil
}

// inheritedTokens returns the context a turn continues, 0 when it is unknown: a
// flat quote covers only what the gateway can see, as over HTTP. Parameters: ctx
// carries the request and parentID is the previous response.
func (s *responseWSTurns) inheritedTokens(ctx context.Context, parentID string) int {
	s.mu.Lock()
	tokens, known := s.contexts[parentID]
	s.mu.Unlock()
	if known {
		return tokens
	}
	tokens, err := s.tier.inherited(ctx, parentID)
	if err != nil {
		gmw.GetLogger(ctx).Debug("quote a WebSocket continuation without its parent's context", zap.Error(err))
		return 0
	}
	return tokens
}

// accept commits the funds of a quoted frame after its hold succeeded. Parameters:
// quote and added are the results of quote.
func (s *responseWSTurns) accept(quote, added int64) {
	s.tier.accepted(quote, added)
}

// prepare returns the frame to dispatch for the admitted create and opens its
// turn. Parameters: frame is the frame after ownership and model checks. Returns:
// the frame, the tier it states and an encoding error.
func (s *responseWSTurns) prepare(frame []byte) ([]byte, string, error) {
	outbound, _, tier, err := s.controlledCreate(frame)
	if err != nil {
		return nil, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prepared++
	s.admitted.started = time.Now()
	s.open[s.prepared] = s.admitted
	return outbound, tier, nil
}

// observe collects streamed output while the running turn has no output bound.
// Parameters: event is one provider event.
func (s *responseWSTurns) observe(event []byte) {
	s.tier.observe(event)
	if !bytes.Contains(event, []byte(".delta")) || bytes.Contains(event, []byte(`.audio.`)) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if turn := s.running(); turn == 0 || s.open[turn].uncapped == nil {
		return
	}
	var delta struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	}
	if json.Unmarshal(event, &delta) == nil && strings.HasSuffix(delta.Type, ".delta") {
		s.output.WriteString(delta.Delta)
		s.rawReasoning = s.rawReasoning || delta.Type == "response.reasoning_text.delta"
	}
}

// running returns the oldest open turn, 0 when none is open. A socket answers its
// creates in order. The caller holds mu.
func (s *responseWSTurns) running() int64 {
	oldest := int64(0)
	for turn := range s.open {
		if oldest == 0 || turn < oldest {
			oldest = turn
		}
	}
	return oldest
}

// settle closes a turn whose cost is known and frees the rest of its allowance.
// Parameters: outcome is reported by the proxy, in the order turns end.
func (s *responseWSTurns) settle(outcome openai.ResponseAPIWSTurnOutcome) {
	var result quotautil.ComputeResult
	if outcome.Receipt != nil {
		result = s.price(*outcome.Receipt)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	allowance := s.open[outcome.Turn]
	delete(s.open, outcome.Turn)
	s.output.Reset()
	s.rawReasoning = false
	charge := result.TotalQuota
	if result.UnpricedUsage {
		// A price the tariff cannot confirm never falls below the turn's allowance.
		charge = max(charge, allowance.quota)
	}
	s.adjust += charge - allowance.quota
	if outcome.Receipt == nil {
		return
	}
	s.measured++
	s.charged = saturatingQuotaAdd(s.charged, charge)
	if receipt := outcome.Receipt; outcome.ResponseID != "" && len(s.contexts) < maxTrackedWSContexts {
		s.contexts[outcome.ResponseID] = receipt.PromptTokens + receipt.CachedTokens + receipt.CacheWrite5mTokens +
			receipt.CacheWrite1hTokens + receipt.CacheWrite12hTokens + receipt.CompletionTokens
	}
}

// unused reports whether the provider did no work for the socket, which then costs
// nothing: no create was dispatched, which is the only frame a caller may send, or
// the provider refused all of them.
func (s *responseWSTurns) unused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.measured == 0 && len(s.open) == 0
}

// finish records on usage the least charge the socket can settle at when its usage
// is labelled an estimate: the measured turns, the tools they used and the price of
// every turn without a receipt (see unmeasuredTurn). The hold the socket opened with
// stays the least charge where an allowance has no reliable bound. Parameters: usage
// is the settled usage including tool costs; it is changed in place.
func (s *responseWSTurns) finish(usage *relaymodel.Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if usage == nil || s.receiptOnly || s.prepared == 0 {
		return
	}
	floor := saturatingQuotaAdd(s.charged, usage.ToolsCost)
	running := s.running()
	for turn, allowance := range s.open {
		floor = saturatingQuotaAdd(floor, s.unmeasuredTurn(allowance, turn == running))
	}
	if !s.tier.enabled || (s.charged == 0 && len(s.open) == 0) {
		floor = max(floor, s.handshake)
	}
	usage.BillingEstimateQuotaFloor = floor
}

// unmeasuredTurn prices a turn that ended without a receipt by the same rule as an
// HTTP request: its whole allowance when the client capped the output, and otherwise
// its prompt, the output that arrived and the reasoning that can be missing from it.
// When nothing arrived, any model may have answered all the same.
// Parameters: allowance is the turn's allowance and running reports the turn that
// the provider was answering; later turns had not started. Returns: the quota.
func (s *responseWSTurns) unmeasuredTurn(allowance responseWSAllowance, running bool) int64 {
	if allowance.uncapped == nil {
		return allowance.quota
	}
	f := s.tier
	output, elapsed, seen := 0, time.Duration(0), false
	if running {
		output = openai.CountTokenText(s.output.String(), f.meta.ActualModelName)
		elapsed, seen = max(time.Since(allowance.started), 0), s.rawReasoning
	}
	unseen := newUnseenOutput(&f.meta, f.meta.ActualModelName, f.configs, f.provider, allowance.controls)
	output += unseen.hidden(output, relaymodel.LocalOutputEstimate(seen), elapsed)
	// A quote without output means the model's maximum.
	return allowance.uncapped(max(output, 1))
}

// price returns the charge of one receipt at the socket's tariff. Parameters:
// receipt is the usage of one response.
func (s *responseWSTurns) price(receipt relaymodel.UsageReceipt) quotautil.ComputeResult {
	return quotautil.Compute(s.computeInput(&relaymodel.Usage{SettlementReceipts: []relaymodel.UsageReceipt{receipt}}, ""))
}

// computeInput returns the socket's prices for one quota calculation. Parameters:
// usage is the usage to price and tier the requested service tier.
func (s *responseWSTurns) computeInput(usage *relaymodel.Usage, tier string) quotautil.ComputeInput {
	f := s.tier
	return quotautil.ComputeInput{Usage: usage, ModelName: f.meta.ActualModelName, ModelRatio: f.modelRatio,
		ChannelModelRatio: f.modelRatios, GroupRatio: f.groupRatio, ChannelModelConfigs: f.configs,
		ChannelCompletionRatio: f.completionRatios, PricingAdaptor: f.provider, RequestTime: f.meta.StartTime,
		ServiceTier: tier, ResidencyMultiplier: adaptor.ResidencyMultiplier(f.provider, &f.meta)}
}

// responseWSTurnRefusal converts a quote error into the reason the socket closes
// with. Parameters: err is the result of responseWSTurns.quote. Returns: a client
// error, or a server error when the parent's stored usage cannot be read.
func responseWSTurnRefusal(err error) *openai.ResponseAPIWSAdmissionFundingError {
	refusal := &openai.ResponseAPIWSAdmissionFundingError{Code: "invalid_response_tier_quote", StatusCode: http.StatusBadRequest, Cause: err}
	if errors.Is(err, errResponseContinuationStoreUnavailable) {
		refusal.Code, refusal.StatusCode = codeStateStoreUnavailable, http.StatusServiceUnavailable
	} else if _, unbillable := unbillableRequestControlError(err); unbillable {
		refusal.Code = "request_control_not_priced"
	}
	return refusal
}

// settlementFloorKey carries the least charge of an estimated settlement.
type settlementFloorKey struct{}

// withSettlementFloor attaches the least charge of an estimated settlement that
// covers several turns, whose reservation also holds allowances of measured turns.
// Parameters: ctx is the settlement context and usage may carry the floor.
// Returns: ctx unchanged when usage has none.
func withSettlementFloor(ctx context.Context, usage *relaymodel.Usage) context.Context {
	if usage == nil || usage.BillingEstimateQuotaFloor <= 0 {
		return ctx
	}
	return context.WithValue(ctx, settlementFloorKey{}, usage.BillingEstimateQuotaFloor)
}

// hasSettlementFloor reports whether ctx settles several turns whose estimates are
// already complete. Parameters: ctx is the settlement context.
func hasSettlementFloor(ctx context.Context) bool {
	_, ok := ctx.Value(settlementFloorKey{}).(int64)
	return ok
}

// estimatedSettlementFloor returns the least charge of a settlement whose usage is
// an estimate. Parameters: ctx may carry a floor of withSettlementFloor and
// reservation is the quota held for the request. Returns: that floor, or the whole
// reservation when the settlement covers a single request.
func estimatedSettlementFloor(ctx context.Context, reservation int64) int64 {
	if floor, ok := ctx.Value(settlementFloorKey{}).(int64); ok {
		return floor
	}
	return reservation
}
