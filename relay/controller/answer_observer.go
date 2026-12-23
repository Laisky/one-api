package controller

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// unpricedServedModelLoggedKey marks a request that logged a served model without a price.
const unpricedServedModelLoggedKey = "unpriced_served_model_logged"

// answerObserver reads what a provider's answer states about its own price while the
// answer passes through unchanged: the processing tier and the model that did the work.
// The response handlers drop or rename both. A nil observer does nothing.
type answerObserver struct {
	io.ReadCloser
	// ownTier marks a provider whose adaptor reads the tier from its own receipt.
	ownTier bool
	// mu serializes observation with attach: a stream reader can finish late.
	mu       sync.Mutex
	answer   relaymodel.AnswerReader
	finished bool
	served   []string
	tier     string
}

// observeAnswer attaches an observer to an upstream response. Call it once per attempt,
// before anything reads the body. Parameters: meta identifies the attempt and resp is
// the response, whose Body is replaced by a pass-through reader. Returns: the observer,
// or nil when there is no body.
func observeAnswer(meta *metalib.Meta, resp *http.Response) *answerObserver {
	if meta == nil || resp == nil || resp.Body == nil {
		return nil
	}
	observer := &answerObserver{ReadCloser: resp.Body, ownTier: adaptor.PublishesServiceTiers(resolvePricingAdaptor(meta))}
	observer.answer.EventStream = strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	resp.Body = observer
	return observer
}

// Unwrap exposes the provider body so transport cancellation provenance
// (adaptor.ResponseTransportOwnsCancellation) sees through this observer. It takes no
// parameters and returns the wrapped body.
func (o *answerObserver) Unwrap() io.ReadCloser { return o.ReadCloser }

// Read forwards provider bytes unchanged and observes them. Parameters and returns
// follow io.Reader.
func (o *answerObserver) Read(p []byte) (int, error) {
	n, err := o.ReadCloser.Read(p)
	if n > 0 {
		o.mu.Lock()
		if !o.finished {
			o.answer.Observe(p[:n])
		}
		o.mu.Unlock()
	}
	return n, err
}

// attach records what the answer stated on the usage that settlement prices. A tier that
// its handler already read stays. Calling it again completes a usage that the stream tracker
// estimated after a broken answer. Parameters: c and meta identify the attempt, and usage is
// the receipt, nil when the answer produced none.
func (o *answerObserver) attach(c *gin.Context, meta *metalib.Meta, usage *relaymodel.Usage) {
	if o == nil || usage == nil {
		return
	}
	o.mu.Lock()
	if !o.finished {
		o.served, o.tier = o.answer.Finish()
		o.finished = true
	}
	served, tier := o.served, o.tier
	o.mu.Unlock()
	if tier != "" && !o.ownTier && usage.ServiceTier == "" {
		usage.ServiceTier = tier
		gmw.GetLogger(c).Debug("provider reported its processing tier", zap.String("service_tier", tier))
	}
	attachAnsweringModels(c, meta, usage, served)
}

// attachAnsweringModels records on a usage which models can have done its work, for the
// prices that settlement compares. A provider that lists the work of each model has
// already said it. Parameters: c and meta identify the attempt,
// usage is the receipt, changed in place, and served are the names in the answer.
func attachAnsweringModels(c *gin.Context, meta *metalib.Meta, usage *relaymodel.Usage, served []string) {
	if usage == nil || usage.Answering != nil || len(usage.SettlementReceipts) > 0 || usage.Realtime != nil {
		return
	}
	if meta.ModelChoice != nil && len(meta.ModelChoice.Priced) > 0 {
		usage.Answering = &relaymodel.AnsweringModels{Served: served, Listed: meta.ModelChoice.Priced}
		return
	}
	served = slices.DeleteFunc(slices.Clone(served), func(name string) bool {
		return relaymodel.SameModelName(meta.ActualModelName, name)
	})
	if len(served) > 0 {
		usage.Answering = &relaymodel.AnsweringModels{Served: served}
		warnUnpricedServedModels(c, meta, served)
	}
}

// claudeAnswerModels returns the model that a buffered Claude answer names. Parameters:
// answer may be nil for a round without a readable answer.
func claudeAnswerModels(answer *anthropic.Response) []string {
	if answer == nil || answer.Model == "" {
		return nil
	}
	return []string{answer.Model}
}

// warnUnpricedServedModels logs, once per request, the served models that have no price on
// the channel, whose work the requested model's price then bills. Parameters: c and meta
// identify the attempt and served are names from the answers.
func warnUnpricedServedModels(c *gin.Context, meta *metalib.Meta, served []string) {
	unpriced := channelModelPrices(c, meta).UnpricedServedModels(served)
	if len(unpriced) == 0 || c.GetBool(unpricedServedModelLoggedKey) {
		return
	}
	c.Set(unpricedServedModelLoggedKey, true)
	lg := gmw.GetLogger(c)
	lg.Warn("the provider answered with a model that has no price on this channel; charging the requested model's price, set a price for it in the channel's model_configs",
		zap.Strings("served_models", unpriced), zap.String("requested_model", meta.ActualModelName),
		zap.Int("channel_id", meta.ChannelId), zap.Int("channel_type", meta.ChannelType))
}

// channelModelPrices returns the price sources of an attempt without any usage, to look
// up models by name. Parameters: c holds the channel and meta identifies the attempt.
func channelModelPrices(c *gin.Context, meta *metalib.Meta) quotautil.ComputeInput {
	provider := resolvePricingAdaptor(meta)
	input := quotautil.ComputeInput{ModelName: meta.ActualModelName, PricingAdaptor: provider, RequestTime: meta.StartTime,
		ResidencyMultiplier: adaptor.ResidencyMultiplier(provider, meta)}
	if claudeChannelRecord(c) != nil {
		input.ChannelModelRatio, input.ChannelCompletionRatio = getChannelRatios(c)
		input.ChannelModelConfigs = getChannelModelConfigs(c)
	}
	return input
}
