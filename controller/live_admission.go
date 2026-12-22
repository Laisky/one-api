package controller

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/tooling"
)

// liveToolPricer prices the hosted tool work of one delegated response. Parameters:
// modelName is the backend model and tools counts the work by canonical name.
// Returns: the quota per tool and whether every tool has a price.
type liveToolPricer func(modelName string, tools map[string]int64) (map[string]int64, bool)

// liveAdmission decides what a caller may start on one routed channel and what the
// gateway can bill there. It copies everything it needs from the request, because a
// session outlives its HTTP handler.
type liveAdmission struct {
	ctx     context.Context
	meta    *meta.Meta
	channel *model.Channel
	// allowedModels is the token's model allow-list, empty without one.
	allowedModels string
	// pricing and prices are the token and hosted tool prices that bill the session,
	// which an existing session keeps when its channel changes.
	pricing quotautil.ComputeInput
	prices  *model.Channel

	mu sync.Mutex
	// coversTool, when set, reports whether the session's accounting already charges a
	// tool price. A sideband uses it, because that accounting may run in another
	// instance and cannot be told a higher price.
	coversTool func(string) bool
	// toolPrices lists the hosted tool prices admitted so far and onTools hands
	// later ones to the session's accounting.
	toolPrices []string
	onTools    func([]string)
}

// newLiveAdmission captures the admission rules of a routed request. Parameters: c
// is the request and relayMeta its channel, payer and mapped model. Returns: the
// admission.
func newLiveAdmission(c *gin.Context, relayMeta *meta.Meta) *liveAdmission {
	clone := *relayMeta
	admission := &liveAdmission{ctx: relayctx.Detach(c), meta: &clone, allowedModels: c.GetString(ctxkey.AvailableModels)}
	if value, ok := c.Get(ctxkey.ChannelModel); ok {
		admission.channel, _ = value.(*model.Channel)
	}
	admission.prices = admission.channel
	admission.pricing = liveSessionPricing(admission.ctx, &clone, admission.prices, c.GetFloat64(ctxkey.ChannelRatio))
	return admission
}

// existingLiveAdmission returns the rules for a session that already runs or has ended.
// Parameters: ctx carries the logger, relayMeta and channel come from liveSessionChannel
// and record is the session. Returns: the admission, which bills the prices the session
// was admitted at.
func existingLiveAdmission(ctx context.Context, relayMeta *meta.Meta, channel *model.Channel, record *model.LiveSession) *liveAdmission {
	admission := &liveAdmission{ctx: ctx, meta: relayMeta, channel: channel, prices: channel}
	billing := *relayMeta
	if priced, err := record.PricingChannel(); err != nil {
		gmw.GetLogger(ctx).Error("GPT-Live session prices are unreadable; using the channel's current ones",
			zap.String("live_session_id", record.ID), zap.Error(err))
	} else if priced != nil {
		// The provider's regional surcharge belongs to the price.
		admission.prices, billing.BaseURL = priced, priced.GetBaseURL()
	}
	admission.pricing = liveSessionPricing(ctx, &billing, admission.prices, record.GroupRatio)
	return admission
}

// liveSessionPricing resolves the prices of a session. Parameters: ctx carries the
// logger, relayMeta the routed model and session start, channel its price overrides
// (nil when the channel is gone) and group the group multiplier. Returns: the
// pricing inputs without usage.
func liveSessionPricing(ctx context.Context, relayMeta *meta.Meta, channel *model.Channel, group float64) quotautil.ComputeInput {
	input := quotautil.ComputeInput{ModelName: relayMeta.ActualModelName, GroupRatio: group, RequestTime: relayMeta.StartTime,
		PricingAdaptor: resolveRealtimePricingAdaptor(relayMeta)}
	if channel != nil {
		input.ChannelModelRatio = channel.GetModelRatioFromConfigsWithContext(ctx)
		input.ChannelModelConfigs = channel.GetModelPriceConfigsWithContext(ctx)
		input.ChannelCompletionRatio = channel.GetCompletionRatioFromConfigsWithContext(ctx)
	}
	input.ModelRatio = pricing.ResolveModelRatioAt(relayMeta.ActualModelName, input.ChannelModelConfigs, input.ChannelModelRatio, input.PricingAdaptor, relayMeta.StartTime)
	input.ResidencyMultiplier = adaptor.ResidencyMultiplier(input.PricingAdaptor, relayMeta)
	input.ModelResidency = adaptor.ModelResidency(input.PricingAdaptor, relayMeta)
	return input
}

// policy returns the event and settings policy of one session. It takes no
// parameters.
func (a *liveAdmission) policy() *openai.LiveSessionPolicy {
	return openai.NewLiveSessionPolicy(a.backend, a.decisions)
}

// authorize checks that the caller may use a model through this channel. Parameters:
// name is the caller's model name. Returns: nil or the refusal.
func (a *liveAdmission) authorize(name string) error {
	if a.allowedModels != "" && !middleware.IsModelInList(name, a.allowedModels) {
		return errors.WithStack(&openai.LiveControlError{Code: "model_not_allowed",
			Message: "this API key does not have permission to use the model: " + name})
	}
	if a.channel != nil && !a.channel.SupportsModel(name) {
		return errors.WithStack(&openai.LiveControlError{Code: "model_not_available",
			Message: "the GPT-Live channel does not provide the model: " + name})
	}
	return nil
}

// callerModel finds the name under which the caller may use a model that the provider
// reports for an existing session. Parameters: upstream is the provider's name.
// Returns: the caller's name, or the refusal when no permitted name maps to it.
func (a *liveAdmission) callerModel(upstream string) (string, error) {
	names := []string{upstream}
	for _, alias := range slices.Sorted(maps.Keys(a.meta.ModelMapping)) {
		if alias != upstream {
			names = append(names, alias)
		}
	}
	var refusal error
	for _, name := range names {
		if meta.GetMappedModelName(name, a.meta.ModelMapping) != upstream {
			continue
		}
		err := a.authorize(name)
		if err == nil {
			return name, nil
		}
		if refusal == nil {
			refusal = err
		}
	}
	if refusal == nil {
		refusal = errors.WithStack(&openai.LiveControlError{Code: "model_not_available",
			Message: "the GPT-Live channel does not provide the session's delegated model"})
	}
	return "", refusal
}

// billable checks that backend work of the given settings has a positive price.
// Parameters: record is a probe receipt. Returns: nil or a refusal reason.
func (a *liveAdmission) billable(record realtime.Record) error {
	if cost, unpriced := priceRealtimeRecord(a.pricing, record, 1); unpriced || cost <= 0 {
		return errors.WithStack(&openai.LiveControlError{Code: "model_pricing_not_configured",
			Message: "the delegated model or its service tier has no token price on this gateway: " + record.Model})
	}
	return nil
}

// backend admits delegated Responses settings. Parameters: request is the complete
// set of settings. Returns: the provider model and default output limit
// min(model maximum output, DEFAULT_MAX_TOKEN), or the refusal.
func (a *liveAdmission) backend(request openai.LiveBackendRequest) (openai.LiveBackendGrant, error) {
	if openai.IsLiveModel(request.Model) {
		return openai.LiveBackendGrant{}, errors.WithStack(&openai.LiveControlError{Code: "invalid_delegation",
			Message: "a GPT-Live model cannot be a delegated Responses backend"})
	}
	if err := a.authorize(request.Model); err != nil {
		return openai.LiveBackendGrant{}, err
	}
	grant := openai.LiveBackendGrant{Model: meta.GetMappedModelName(request.Model, a.meta.ModelMapping), MaxOutputTokens: config.DefaultMaxToken}
	const probe = 1 << 20
	if err := a.billable(realtime.Record{Model: grant.Model, ServiceTier: request.ServiceTier,
		Tokens: realtime.Tokens{Input: probe, Text: probe, Output: probe, OutputText: probe}}); err != nil {
		return openai.LiveBackendGrant{}, err
	}
	if err := a.hostedTools(grant.Model, request); err != nil {
		return openai.LiveBackendGrant{}, err
	}
	cfg, _ := pricing.ResolveModelConfigRatioOnly(grant.Model, a.pricing.ChannelModelConfigs, a.pricing.PricingAdaptor, a.pricing.RequestTime)
	if cfg.MaxOutputTokens > 0 {
		grant.MaxOutputTokens = min(grant.MaxOutputTokens, int(cfg.MaxOutputTokens))
	}
	return grant, nil
}

// decisions admits GPT-Live Decisions. Parameters: name is the Decisions model.
// Returns: nil or the refusal.
func (a *liveAdmission) decisions(name string) error {
	if name != realtime.LiveDecisionModel {
		return errors.WithStack(&openai.LiveControlError{Code: "invalid_delegation",
			Message: "GPT-Live Decisions require " + realtime.LiveDecisionModel})
	}
	if err := a.authorize(name); err != nil {
		return err
	}
	return a.billable(realtime.Record{Model: name, Tokens: realtime.Tokens{Input: 1 << 20, Text: 1 << 20}})
}

// hostedTools admits provider tools only when the channel allows them and their
// per-call work has a price. Parameters: modelName is the backend model and request
// carries the declared tools. Returns: nil or the refusal.
func (a *liveAdmission) hostedTools(modelName string, request openai.LiveBackendRequest) error {
	if len(request.Tools) == 0 {
		return nil
	}
	refuse := func(err error) error {
		return errors.WithStack(&openai.LiveControlError{Code: "unsupported_live_tool", Message: err.Error()})
	}
	if err := tooling.AdmitHostedTools(a.ctx, a.toolPolicy(a.channel), modelName, request.Tools); err != nil {
		return refuse(err)
	}
	prices, err := tooling.HostedToolKeys(request.ToolDeclarations)
	if err != nil {
		return refuse(err)
	}
	if a.coversTool != nil {
		for _, price := range prices {
			if !a.coversTool(price) {
				return refuse(errors.Errorf("%s costs more than the tools this session was created with; configure it when creating the session", price))
			}
		}
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.onTools != nil {
		a.onTools(prices)
		return nil
	}
	a.toolPrices = append(a.toolPrices, prices...)
	return nil
}

// bindTools connects admitted tool prices to a session's accounting. Parameters:
// declare receives the prices admitted so far and every later one. Returns: none.
func (a *liveAdmission) bindTools(declare func([]string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	declare(a.toolPrices)
	a.toolPrices, a.onTools = nil, declare
}

// toolPolicy names whose whitelist and prices govern hosted tools. Parameters: channel
// is the channel in force, or nil. Returns: the policy.
func (a *liveAdmission) toolPolicy(channel *model.Channel) tooling.HostedToolPolicy {
	return tooling.HostedToolPolicy{Channel: channel, ChannelType: a.meta.ChannelType, Provider: a.pricing.PricingAdaptor, At: a.pricing.RequestTime,
		Residency: a.pricing.ModelResidency}
}

// priceTools is the channel's liveToolPricer. Hosted tools are charged outside the
// group multiplier, exactly as on the HTTP endpoints.
func (a *liveAdmission) priceTools(modelName string, tools map[string]int64) (map[string]int64, bool) {
	_, charge, err := tooling.PriceHostedToolCalls(a.ctx, a.toolPolicy(a.prices), modelName, tools, 1)
	return charge, err == nil
}

// newLiveLedger returns the accounting state of a session that has not started.
// Parameters: policy holds the admitted settings and video whether the caller offers
// video input. Returns: the ledger.
func newLiveLedger(policy *openai.LiveSessionPolicy, video bool) *realtime.OpenAILiveLedger {
	ledger := realtime.NewOpenAILiveLedger()
	ledger.SetBackend(policy.Backend())
	ledger.SetConfiguration(policy.Configuration())
	ledger.SetVideo(video)
	if policy.Deciding() {
		ledger.DeclareDecisions()
	}
	return ledger
}

// buildLiveEngine assembles the accounting of a session without touching durable
// state. Parameters: ctx is detached and carries the logger, lg logs, admission holds
// the prices, record the session identity and ledger its evidence. Returns: the
// engine, owned by record.LeaseOwner.
func buildLiveEngine(ctx context.Context, lg glog.Logger, admission *liveAdmission, record model.LiveSession, ledger *realtime.OpenAILiveLedger) *liveEngine {
	engine := &liveEngine{pricing: admission.pricing, tools: admission.priceTools, ledger: ledger}
	engine.initHold(ctx, lg, "GPT-Live session", admission.meta, record)
	return engine
}

// admissionHold prices the first minute of a new session, which its payer must be able
// to fund. It takes no parameters. Returns: the quota, or an errkind.Config error when
// the session has no price.
func (e *liveEngine) admissionHold() (int64, error) {
	quote := e.quoteLocked(e.started, e.timings.Lookahead)
	if !quote.result.UnpricedUsage {
		return quote.result.TotalQuota, nil
	}
	if e.record.Video {
		return 0, errkind.ConfigErr(errors.New("the GPT-Live model has no session-duration or video-input price on this channel; send an audio-only offer"))
	}
	return 0, errkind.ConfigErr(errors.New("the GPT-Live model has no session-duration price on this channel"))
}

// openLiveEngine reserves the first minute of a session and records it durably
// before anything reaches the provider. Parameters: c is the request, admission its
// rules, policy the admitted settings and creation the transport, any video offer and
// the provider session when it is already known. Returns: the engine; an errkind.Config
// error means the session has no price, an errkind.InsufficientQuota error that the
// payer cannot fund it and errLiveStopping that the gateway is shutting down.
func openLiveEngine(c *gin.Context, admission *liveAdmission, policy *openai.LiveSessionPolicy, creation liveCreation) (*liveEngine, error) {
	if liveSessionLifecycleContext().Err() != nil {
		return nil, errkind.ConfigErr(errLiveStopping)
	}
	relayMeta, backend := admission.meta, policy.Backend()
	ledger := newLiveLedger(policy, creation.video)
	record, err := newLiveRecord(c, creation.transport, relayMeta, admission.pricing.GroupRatio, admission.prices)
	if err != nil {
		return nil, err
	}
	record.Video, record.ProviderSessionID = creation.video, creation.sessionID
	record.BackendModel, record.BackendMaxOutput, record.WebhookAtMs = backend.Model, backend.MaxOutput, creation.webhookAt()
	engine := buildLiveEngine(admission.ctx, gmw.GetLogger(c), admission, record, ledger)

	admission.bindTools(engine.declareTools)

	hold, err := engine.admissionHold()
	if err != nil {
		return nil, err
	}
	state, err := ledger.ExportState()
	if err != nil {
		return nil, errors.Wrap(err, "export new GPT-Live session state")
	}
	return engine, engine.open(c, hold, state)
}
