package controller

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// imageJob is one attempt of an image request: what the provider is asked to render, what
// that costs, and the charge derived from the receipt.
type imageJob struct {
	c       *gin.Context
	meta    *metalib.Meta
	request *relaymodel.ImageRequest
	client  imageClientValues
	// model is the priced model and visible the one that logs show.
	model, visible string
	prices         quotautil.ComputeInput
	billed         billedGroup
	tariff         *relayadaptor.ImagePricingConfig
	together       *togetherImageRequest
	rawBody        []byte
	wire           imageWireRequest

	requested int // the client's image count
	rendered  imageRendered
	// unitUsd is the price of one image, scaled by tier. For GPT Image 2.5/2.6 it is only
	// the reservation and fallback, and derived reports that it is OpenAI's calculator
	// estimate instead of an operator price (see docs/usage/openai-image25-billing.md).
	unitUsd, tier float64
	derived       bool
	megapixel     *imageMegapixelCharge
	// usageTariff holds the token prices of a GPT Image 2.5/2.6 receipt at request start.
	usageTariff relayadaptor.ModelConfig

	charge                         imageQuotaSummary
	promptTokens, completionTokens int
}

// RelayImageHelper relays one image request and settles its charge exactly once.
// Parameter c carries request, routing and quota metadata; the mode is read from its
// metadata. Returns: a client-facing relay error or nil on success.
func RelayImageHelper(c *gin.Context, _ int) *relaymodel.ErrorWithStatusCode {
	j, refusal := prepareImage(c)
	if refusal != nil {
		return refusal
	}
	if refusal := j.price(); refusal != nil {
		return refusal
	}
	held, refusal := openReservation(c, j.meta, j.charge.BaseQuota, "image", j.visible)
	if refusal != nil {
		return refusal
	}
	defer billingAuditSafetyNet(c)
	if held > 0 {
		startRequestCost(c, held)
	}

	resp, err := j.prices.PricingAdaptor.DoRequest(c, j.meta, j.wire.body)
	if err != nil {
		reconcileImageFailureBilling(c, j.meta.TokenId, held, "do_request_failed")
		return openai.ErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}
	recordUpstreamErrorAnswer(c, resp) // before the adaptor consumes the body
	defer j.settle(resp, held)         // also after a panic of the adaptor

	usage, respErr := j.prices.PricingAdaptor.DoResponse(c, resp, j.meta)
	// Settle whatever usage arrived, even when the delivery to the client then failed.
	j.measure(annotateImageStreamUsage(c, usage, j.rendered.Count, j.rendered.PartialImages))
	return respErr
}

// prepareImage reads an image request, applies the defaults and limits of the model, and
// builds the provider's body. Parameter c is the request context. Returns: the job, or a
// refusal.
func prepareImage(c *gin.Context) (*imageJob, *relaymodel.ErrorWithStatusCode) {
	invalid := func(err error) (*imageJob, *relaymodel.ErrorWithStatusCode) {
		return nil, openai.ErrorWrapper(err, "invalid_image_request", http.StatusBadRequest)
	}
	m := metalib.GetByContext(c)
	request, err := getImageRequest(c, m.Mode)
	if err != nil {
		return invalid(err)
	}
	m.OriginModelName = request.Model
	request.Model = m.ActualModelName
	metalib.Set2Context(c, m)
	if m.ChannelType == channeltype.SiliconFlow {
		if err := openai.PrepareSiliconFlowImage(c, request); err != nil {
			return invalid(err)
		}
	}

	j := &imageJob{c: c, meta: m, request: request, model: request.Model,
		client: imageClientValues{Size: request.Size, Quality: request.Quality, N: request.N}}
	j.prices, j.billed = priceSources(c, m, j.model)
	provider := j.prices.PricingAdaptor
	if provider == nil {
		return nil, openai.ErrorWrapper(errors.Errorf("invalid api type: %d", m.APIType), "invalid_api_type", http.StatusBadRequest)
	}
	// Explicit provider output metadata is an endpoint contract, not a tariff.
	// Unknown custom image catalogs remain compatible with operator pricing.
	outputs := provider.GetDefaultModelPricing()[j.model].OutputModalities
	if len(outputs) > 0 && !slices.ContainsFunc(outputs, func(output string) bool { return strings.EqualFold(output, "image") }) {
		return nil, openai.ErrorWrapper(errors.New("model does not support the image endpoint"), "model_endpoint_mismatch", http.StatusBadRequest)
	}

	tariff, _ := pricing.ResolveImagePricing(j.model, j.prices.ChannelModelConfigs, provider, m.StartTime)
	j.tariff = completeStrictGPTImageDefaults(j.model, tariff)
	if err := prepareImageRequest(request, j.tariff, m); err != nil {
		return invalid(err)
	}
	// Together renders the width/height it receives and ignores size, so its
	// billed size comes from those controls and is forwarded as them.
	var refusal *relaymodel.ErrorWithStatusCode
	if j.together, refusal = prepareTogetherImageRequest(c, m, request, j.client.Size, j.tariff); refusal != nil {
		return nil, refusal
	}
	if refusal := validateImageRequest(request, m, j.tariff); refusal != nil {
		return nil, refusal
	}
	if j.tier, err = getImageCostRatio(request, j.tariff); err != nil {
		return nil, openai.ErrorWrapper(err, "get_image_cost_ratio_failed", http.StatusInternalServerError)
	}

	request.Model = metalib.GetMappedModelName(j.model, billingratio.ImageOriginModelName)
	j.visible = userVisibleModelName(m, request.Model)
	c.Set(ctxkey.ResponseFormat, request.ResponseFormat)
	if j.rawBody, err = common.GetRequestBody(c); err != nil {
		return nil, openai.ErrorWrapper(err, "get_request_body_failed", http.StatusInternalServerError)
	}
	provider.Init(m)
	j.wire, refusal = buildImageWireRequest(c, m, provider, request, j.rawBody, m.OriginModelName != m.ActualModelName, j.together)
	return j, refusal
}

// price sets the price of the images that the provider is asked to render, whichever source
// prices each one, and the charge without a usable receipt, which is also the reservation.
// It takes no parameters. Returns: a refusal when there is no safe price.
func (j *imageJob) price() *relaymodel.ErrorWithStatusCode {
	request, group := j.request, j.billed.Ratio
	if override, ok := getChannelImageTierOverride(j.prices.ChannelModelRatio, j.model, request.Size, request.Quality); ok {
		j.tier = override
	}
	// Together bills steps above a model's published default proportionally.
	j.tier *= j.together.stepMultiplier()
	if j.tariff != nil {
		j.unitUsd = j.tariff.PricePerImageUsd
	}
	// An opt-in megapixel tariff replaces the flat render price with the price
	// of the requested output size plus every uploaded reference image.
	var refusal *relaymodel.ErrorWithStatusCode
	if j.megapixel, refusal = quoteImageMegapixelCharge(j.c, j.rawBody, request, j.tariff, j.together.quoteOptions()); refusal != nil {
		return refusal
	}
	if j.megapixel != nil {
		j.unitUsd = j.megapixel.Quote.UnitUsd
	}

	j.requested = max(request.N, 1)
	count, strict := j.requested, usesStrictGPTImageTokenBilling(j.model)
	if j.meta.ChannelType == channeltype.Replicate {
		count = 1
	}
	j.rendered = renderedImageRequest(request, j.client, count, j.wire.reencoded, strict)
	if strict {
		j.usageTariff = resolveStrictGPTImageUsageConfig(j.model, j.prices.ChannelModelConfigs, j.prices.ChannelModelRatio, j.prices.PricingAdaptor, j.meta.StartTime)
		if j.megapixel == nil {
			if err := j.deriveStrictReservation(); err != nil {
				return openai.ErrorWrapper(err, "image_billing_not_configured", http.StatusServiceUnavailable)
			}
		}
	}
	if err := validateStrictGPTImageBilling(j.model, j.unitUsd, j.tier, group, j.rendered.Count); err != nil {
		return openai.ErrorWrapper(err, "image_billing_not_configured", http.StatusServiceUnavailable)
	}
	base, err := calculateImageBaseQuota(j.unitUsd, j.prices.ModelRatio*group, j.tier, group, j.rendered.Count)
	if err != nil {
		// The count is what the provider is asked to render, the client's own
		// n for a verbatim body, so this is the client's error.
		return openai.ErrorWrapper(err, "image_quota_out_of_range", http.StatusBadRequest)
	}
	if j.meta.ChannelType == channeltype.SiliconFlow {
		// This native profile has a fixed per-image tariff. An unknown model
		// without an explicit tariff is not safe to bill at a token fallback.
		if j.tariff == nil {
			return openai.ErrorWrapper(errors.New("configure an image tariff for this model"), "image_pricing_missing", http.StatusBadRequest)
		}
		base, err = decimalQuotaProduct(j.unitUsd, billingratio.QuotaPerUsd, group, j.tier, float64(j.rendered.Count))
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_image_pricing", http.StatusBadRequest)
		}
	}
	j.charge.BaseQuota = base
	j.measure(nil)
	return nil
}

// deriveStrictReservation prices a GPT Image 2.5/2.6 request without an operator price per
// image at OpenAI's calculator estimate, instead of refusing it. It takes no parameters.
// Returns: an error for an edit, whose reference images are billed as image input tokens
// that no published rule bounds.
func (j *imageJob) deriveStrictReservation() error {
	if j.unitUsd <= 0 {
		if j.request.IsEdit {
			return strictGPTImageEditFallbackError()
		}
		if strictGPTImageDefaultReservationAllowed(j.model, j.prices.ChannelModelConfigs, j.prices.PricingAdaptor, j.meta.StartTime) {
			j.unitUsd = strictGPTImageDefaultReservationUSD(j.model, j.rendered.Size, j.rendered.Quality,
				len(j.request.Prompt), j.rendered.PartialImages, j.rendered.Count, j.usageTariff)
			j.derived = j.unitUsd > 0
		}
	}
	if j.derived {
		// Size/quality tier multipliers scale a configured per-image price;
		// the derived default already prices size and quality.
		j.tier = 1
	}
	lg := gmw.GetLogger(j.c)
	lg.Debug("strict GPT Image reservation basis",
		zap.String("model", j.model), zap.String("size", j.rendered.Size),
		zap.String("quality", j.rendered.Quality), zap.Int("billed_n", j.rendered.Count),
		zap.Int("partial_images", j.rendered.PartialImages), zap.Bool("body_reencoded", j.wire.reencoded),
		zap.Bool("derived_default", j.derived), zap.Float64("per_image_usd", j.unitUsd))
	return nil
}

// measure sets the charge from the provider's receipt. Parameter usage is the receipt, nil
// when there is none. It returns nothing.
func (j *imageJob) measure(usage *relaymodel.Usage) {
	j.charge = finalizeImageQuota(j.charge.BaseQuota, j.unitUsd > 0, j.model, usage, j.billed.Ratio, j.usageTariff)
	if j.derived && j.charge.EstimateReason == strictImageConfiguredFallbackReason {
		j.charge.EstimateReason = strictImageDefaultFallbackReason
	}
	if usage != nil {
		j.promptTokens, j.completionTokens = usage.PromptTokens, usage.CompletionTokens
	}
}

// settle moves the ledger from the reservation to the charge, before the handler returns
// and on a context that a disconnected client cannot cancel. A 2xx answer is accepted, paid
// work even when the adaptor then fails to decode or deliver it, so the settlement is marked
// before it runs: the retry loop then never replays this attempt on another channel, which
// would also refund the settled charge as an abandoned hold. Parameters: resp is the
// provider's answer and held the reservation. It returns nothing; failures are logged.
func (j *imageJob) settle(resp *http.Response, held int64) {
	c, m, used := j.c, j.meta, j.charge.TotalQuota
	if imageResponseRequiresFailureReconciliation(resp) || c.GetBool(relayadaptor.ImageReceiptRejectedKey) {
		reconcileImageFailureBilling(c, m.TokenId, held, upstreamHTTPErrorReason)
		return
	}
	c.Set(responseSettlementKey, true)

	ctx, cancel := context.WithTimeout(detachForBilling(c), time.Minute)
	defer cancel()
	reason := j.charge.EstimateReason
	if j.megapixel != nil {
		reason = cmp.Or(reason, j.megapixel.EstimateReason)
	}
	entry := newConsumeLog(ctx, m, j.visible)
	entry.Quota, entry.PromptTokens, entry.CompletionTokens = int(used), j.promptTokens, j.completionTokens
	entry.Content = j.logContent()
	entry.Metadata = j.billed.metadata(billingEstimateMetadata(nil, reason))

	lg, provisionalLogID := gmw.GetLogger(c), c.GetInt(ctxkey.ProvisionalLogId)
	// Every image request counts as one request, also when it cost nothing.
	deferred, err := model.SettleQuotaWithRecovery(ctx, model.QuotaDebit{
		UserID: m.UserId, TokenID: m.TokenId, ChannelID: m.ChannelId,
		Amount: used - held, TotalQuota: used, RequestID: entry.RequestId,
		ProvisionalLogID: provisionalLogID, CountUsage: true,
	}, entry, nil)
	if err != nil {
		// Keep the provisional audit rather than claim an unpaid receipt settled.
		// The existing safety net retains possibly accepted work for recovery.
		lg.Error("CRITICAL BILLING AUDIT: image receipt settlement failed",
			zap.String("request_id", entry.RequestId), zap.Int("user_id", m.UserId),
			zap.Int("token_id", m.TokenId), zap.Int64("observed_quota", used),
			zap.Int64("held_quota", held), zap.Error(err))
		return
	}
	markBillingReconciled(c)
	if deferred {
		// Recovery owns the charge, the consume log, the usage and the cost.
		return
	}
	ctx, cancelBookkeeping := model.QuotaBookkeepingContext(ctx)
	defer cancelBookkeeping()
	if err := model.CacheUpdateUserQuota(ctx, m.UserId); err != nil {
		lg.Error("error update user quota cache", zap.Error(err))
	}
	if provisionalLogID == 0 {
		model.RecordConsumeLog(ctx, entry)
	} else if err := model.ReconcileConsumeLog(ctx, provisionalLogID, used, entry.Content, entry.PromptTokens, entry.CompletionTokens,
		entry.ElapsedTime, entry.Metadata); err != nil {
		lg.Error("failed to reconcile provisional log, falling back to new log entry",
			zap.Error(err), zap.Int("provisional_log_id", provisionalLogID))
		model.RecordConsumeLog(ctx, entry)
	}
	model.UpdateUserUsedQuotaAndRequestCountWithContext(ctx, m.UserId, used)
	model.UpdateChannelUsedQuotaWithContext(ctx, m.ChannelId, used)
	finishRequestCost(ctx, m.UserId, entry.RequestId, used)
}

// reconcileImageFailureBilling settles the reservation of an image request that failed.
// A possibly paid attempt keeps its hold, which SettleTerminalRetainedReservation or the
// retry loop publishes; any other is refunded at once. Parameters: c is the request
// context, tokenID the debited token, held the reservation and reason labels the failure.
// It returns nothing; failures are logged for manual reconciliation.
func reconcileImageFailureBilling(c *gin.Context, tokenID int, held int64, reason string) {
	lg := gmw.GetLogger(c)
	markBillingReconciled(c)
	if held > 0 && shouldSkipPreConsumedRefund(c) && !c.GetBool(relayadaptor.ImageReceiptRejectedKey) {
		lg.Warn("skip pre-consumed refund to prevent underbilling",
			zap.Int64("pre_consumed_quota", held), zap.String("reason", reason))
		markRetainedReservationPending(c, reason)
		return
	}

	ctx, cancel := context.WithTimeout(gmw.BackgroundCtx(c), time.Minute)
	defer cancel()
	charged, outcome := int64(0), "refunded"
	if held > 0 {
		if err := model.PostConsumeTokenQuota(ctx, tokenID, -held); err != nil {
			charged, outcome = held, "refund failed; charge retained"
			lg.Error("CRITICAL BILLING AUDIT: image upstream error refund failed",
				zap.Error(err), zap.Int64("pre_consumed_quota", held))
		}
	}
	failure := "request failed"
	if reason == upstreamHTTPErrorReason {
		failure = "upstream error"
	}
	if logID := c.GetInt(ctxkey.ProvisionalLogId); logID > 0 {
		if err := model.ReconcileConsumeLog(ctx, logID, charged, failure+", "+outcome, 0, 0, 0, nil); err != nil {
			lg.Warn("failed to reconcile provisional image log on upstream error",
				zap.Error(err), zap.Int("provisional_log_id", logID))
		}
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(c.GetInt(ctxkey.Id), c.GetString(ctxkey.RequestId), charged); err != nil {
		lg.Warn("failed to reconcile image request cost on upstream error", zap.Error(err))
	}
}

// logContent renders the text of the consume log: size, quality, counts, prices and token
// costs. It takes no parameters. Returns: the text.
func (j *imageJob) logContent() string {
	usd := func(quota int64) float64 { return float64(quota) / billingratio.QuotaPerUsd }
	var text strings.Builder
	fmt.Fprintf(&text, "image model=%s", cmp.Or(j.visible, "unknown"))
	if j.request.Size != "" {
		text.WriteString(" size=" + j.request.Size)
	}
	if j.request.Quality != "" {
		text.WriteString(" quality=" + j.request.Quality)
	}
	fmt.Fprintf(&text, " requested_n=%d billed_n=%d total_usd=%.4f group_rate=%.2f",
		j.requested, j.rendered.Count, usd(j.charge.TotalQuota), j.billed.Group)
	if j.billed.Residency > 0 && j.billed.Residency != 1 {
		fmt.Fprintf(&text, " regional_rate=%.2f", j.billed.Residency)
	}

	unitUsd := j.unitUsd * j.tier
	switch {
	case usesStrictGPTImageTokenBilling(j.model):
		source := "provider_tokens"
		switch {
		case j.charge.TokenQuota == 0 && j.derived:
			source = "default_fallback"
		case j.charge.TokenQuota == 0:
			source = "configured_fallback"
		case j.charge.EstimateReason != "":
			source = "provider_tokens_upper_bound"
		}
		fmt.Fprintf(&text, " billing_source=%s reserved_usd=%.4f fallback_unit_usd=%.4f", source, usd(j.charge.BaseQuota), unitUsd)
	case j.unitUsd > 0:
		fmt.Fprintf(&text, " unit_usd=%.4f tier=%.2f base_usd=%.4f", unitUsd, j.tier, usd(j.charge.BaseQuota))
		text.WriteString(formatImageMegapixelDetail(j.megapixel) + j.together.logDetail())
	case j.prices.ModelRatio > 0:
		fmt.Fprintf(&text, " model_ratio=%.4f", j.prices.ModelRatio)
	}
	if j.charge.TokenQuota > 0 {
		fmt.Fprintf(&text, " token_usd=%.4f", usd(j.charge.TokenQuota))
	}
	return text.String()
}
