package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/replicate"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/relaymode"
)

// RelayImageHelper relays one image request and reconciles its billing state.
// Parameters: c carries request, routing, and quota metadata; relayMode selects
// the image operation. Returns: a client-facing relay error or nil on success.
func RelayImageHelper(c *gin.Context, relayMode int) *relaymodel.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)
	meta := metalib.GetByContext(c)
	imageRequest, err := getImageRequest(c, meta.Mode)
	if err != nil {
		// Let ErrorWrapper handle the logging to avoid duplicate logging
		return openai.ErrorWrapper(err, "invalid_image_request", http.StatusBadRequest)
	}

	// map model name
	var isModelMapped bool
	meta.OriginModelName = imageRequest.Model
	imageRequest.Model = meta.ActualModelName
	isModelMapped = meta.OriginModelName != meta.ActualModelName
	meta.ActualModelName = imageRequest.Model
	metalib.Set2Context(c, meta)

	if meta.ChannelType == channeltype.SiliconFlow {
		if err := openai.PrepareSiliconFlowImage(c, imageRequest); err != nil {
			return openai.ErrorWrapper(err, "invalid_image_request", http.StatusBadRequest)
		}
	}

	var channelModelRatio map[string]float64
	var channelModelConfigs map[string]model.ModelConfigLocal
	if channelModel, ok := c.Get(ctxkey.ChannelModel); ok {
		if channel, ok := channelModel.(*model.Channel); ok {
			channelModelRatio = channel.GetModelRatioFromConfigsWithContext(ctx)
			channelModelConfigs = channel.GetModelPriceConfigsWithContext(ctx)
		}
	}

	// Bind channel-aware catalogs before resolving image defaults or prices.
	adaptor := resolvePricingAdaptor(meta)
	if adaptor == nil {
		return openai.ErrorWrapper(errors.Errorf("invalid api type: %d", meta.APIType), "invalid_api_type", http.StatusBadRequest)
	}

	// Explicit provider output metadata is an endpoint contract, not a tariff.
	// Unknown custom image catalogs remain compatible with operator pricing.
	if catalog, known := adaptor.GetDefaultModelPricing()[imageRequest.Model]; known && len(catalog.OutputModalities) > 0 {
		imageOutput := false
		for _, output := range catalog.OutputModalities {
			imageOutput = imageOutput || strings.EqualFold(output, "image")
		}
		if !imageOutput {
			return openai.ErrorWrapper(errors.New("model does not support the image endpoint"), "model_endpoint_mismatch", http.StatusBadRequest)
		}
	}

	imagePricingCfg, _ := pricing.ResolveImagePricing(imageRequest.Model, channelModelConfigs, adaptor, meta.StartTime)
	imagePricingCfg = completeStrictGPTImageDefaults(imageRequest.Model, imagePricingCfg)
	clientImageSize := imageRequest.Size
	clientImageQuality := imageRequest.Quality
	clientImageN := imageRequest.N
	if err := prepareImageRequest(imageRequest, imagePricingCfg, meta); err != nil {
		return openai.ErrorWrapper(err, "invalid_image_request", http.StatusBadRequest)
	}
	// Together renders the width/height it receives and ignores size, so its
	// billed size comes from those controls and is forwarded as them.
	togetherImage, togetherErr := prepareTogetherImageRequest(c, meta, imageRequest, clientImageSize, imagePricingCfg)
	if togetherErr != nil {
		return togetherErr
	}

	bizErr := validateImageRequest(imageRequest, meta, imagePricingCfg)
	if bizErr != nil {
		return bizErr
	}

	imageCostRatio, err := getImageCostRatio(imageRequest, imagePricingCfg)
	if err != nil {
		return openai.ErrorWrapper(err, "get_image_cost_ratio_failed", http.StatusInternalServerError)
	}

	imageModel := imageRequest.Model
	// Convert the original image model
	imageRequest.Model = metalib.GetMappedModelName(imageRequest.Model, billingratio.ImageOriginModelName)
	visibleModelName := userVisibleModelName(meta, imageRequest.Model)
	c.Set(ctxkey.ResponseFormat, imageRequest.ResponseFormat)

	rawBody, err := common.GetRequestBody(c)
	if err != nil {
		return openai.ErrorWrapper(err, "get_request_body_failed", http.StatusInternalServerError)
	}

	var requestBody io.Reader
	// bodyReencoded reports that the provider receives the normalized request
	// (defaults applied, n clamped) rather than the client's body verbatim.
	bodyReencoded := true
	// An edit that must name another model, or reach Azure, is rewritten from
	// the client's own body rather than re-encoded from the typed request, which
	// cannot carry reference images, the mask, or edit-only controls. The
	// provider then receives the client's values, so billing treats it as a
	// verbatim body.
	editRewritten := false
	if meta.Mode == relaymode.ImagesEdits && (isModelMapped || meta.ChannelType == channeltype.Azure) {
		var omit []string
		if meta.ChannelType == channeltype.Azure {
			omit = azureImageEditOmittedFields
		}
		rewritten, ok, rewriteErr := rewriteImageEditBody(c, rawBody, imageRequest.Model, omit)
		if rewriteErr != nil {
			return openai.ErrorWrapper(rewriteErr, "invalid_image_request", http.StatusBadRequest)
		}
		if ok {
			requestBody = bytes.NewReader(rewritten)
			bodyReencoded = false
			editRewritten = true
		}
	}
	// Re-encode a mapped request whenever the typed request was decoded from the
	// body as JSON, so the provider renders the model that billing priced.
	if editRewritten {
		lg.Debug("rewrote image edit body for the provider model",
			zap.String("model", imageRequest.Model), zap.Bool("azure", meta.ChannelType == channeltype.Azure))
	} else if common.IsJSONRequestBody(c, rawBody) &&
		isModelMapped || meta.ChannelType == channeltype.Azure { // make Azure channel request body
		requestToMarshal := any(imageRequest)
		if meta.Mode != relaymode.ImagesEdits &&
			(meta.ChannelType == channeltype.OpenAI || meta.ChannelType == channeltype.Azure) {
			requestToMarshal = buildOpenAIImageRequestForChannel(imageRequest, meta.ChannelType)
		} else if meta.ChannelType == channeltype.Azure {
			// Azure documents neither control for image edits either; keep
			// omitting them as before they were decoded.
			scoped := *imageRequest
			scoped.SafetyIdentifier, scoped.Complexity = "", ""
			requestToMarshal = &scoped
		}
		jsonStr, err := json.Marshal(requestToMarshal)
		if err != nil {
			return openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
		}
		requestBody = bytes.NewBuffer(jsonStr)
	} else {
		requestBody = c.Request.Body
		bodyReencoded = false
	}

	adaptor.Init(meta)

	// these adaptors need to convert the request
	switch meta.ChannelType {
	case channeltype.Zhipu,
		channeltype.Zai,
		channeltype.Ali,
		channeltype.VertextAI,
		channeltype.Baidu,
		channeltype.XAI:
		finalRequest, err := convertImageRequestForUpstream(c, imageRequest, adaptor.ConvertImageRequest)
		if err != nil {
			// Check if this is a validation error and preserve the correct HTTP status code for AWS Bedrock
			if strings.Contains(err.Error(), "does not support image generation") {
				return openai.ErrorWrapper(err, "invalid_request_error", http.StatusBadRequest)
			}

			return openai.ErrorWrapper(err, "convert_image_request_failed", http.StatusInternalServerError)
		}

		jsonStr, err := json.Marshal(finalRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
		}
		requestBody = bytes.NewBuffer(jsonStr)
		bodyReencoded = true
	case channeltype.SiliconFlow:
		converted, err := openai.ConvertSiliconFlowImage(c, imageRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_image_request", http.StatusBadRequest)
		}
		encoded, err := json.Marshal(converted)
		if err != nil {
			return openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
		}
		requestBody = bytes.NewReader(encoded)
		bodyReencoded = true
	case channeltype.Replicate:
		finalRequest, err := convertImageRequestForUpstream(c, imageRequest, replicate.ConvertImageRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "convert_image_request_failed", http.StatusInternalServerError)
		}
		jsonStr, err := json.Marshal(finalRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
		}
		requestBody = bytes.NewBuffer(jsonStr)
		bodyReencoded = true
	case channeltype.TogetherAI:
		encoded, err := togetherImage.body(imageRequest.Model)
		if err != nil {
			return openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
		}
		requestBody = bytes.NewReader(encoded)
		bodyReencoded = true
	case channeltype.OpenAI:
		if meta.Mode != relaymode.ImagesEdits {
			jsonStr, err := json.Marshal(buildOpenAIImageRequestForChannel(imageRequest, meta.ChannelType))
			if err != nil {
				return openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
			}

			requestBody = bytes.NewBuffer(jsonStr)
			bodyReencoded = true
		}
	}

	// Resolve model ratio using unified three-layer pricing (channel overrides → adapter defaults → global fallback)
	// IMPORTANT: Use APIType here (adaptor family), not ChannelType. ChannelType IDs do not map to adaptor switch.
	pricingAdaptor := adaptor
	modelRatio := pricing.ResolveModelRatioAt(imageModel, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	// groupRatio := billingratio.GetGroupRatio(meta.Group)
	groupRatio := c.GetFloat64(ctxkey.ChannelRatio)

	// Channel override for size/quality tier multiplier (optional)
	if override, ok := getChannelImageTierOverride(channelModelRatio, imageModel, imageRequest.Size, imageRequest.Quality); ok {
		imageCostRatio = override
	}
	// Together bills steps above a model's published default proportionally.
	imageCostRatio *= togetherImage.stepMultiplier()

	// PricePerImageUsd is a render price for legacy models, but an optional
	// reservation/fallback override for GPT Image 2.5/2.6, whose default is
	// derived below (see docs/usage/openai-image25-billing.md).
	imagePriceUsd := 0.0
	if imagePricingCfg != nil {
		imagePriceUsd = imagePricingCfg.PricePerImageUsd
	}
	// An opt-in megapixel tariff replaces the flat render price with the price
	// of the requested output size plus every uploaded reference image, so the
	// reservation below and the settlement share one unit price.
	megapixelCharge, megapixelErr := quoteImageMegapixelChargeWithOptions(c, rawBody, imageRequest, imagePricingCfg, togetherImage.quoteOptions())
	if megapixelErr != nil {
		return megapixelErr
	}
	if megapixelCharge != nil {
		imagePriceUsd = megapixelCharge.Quote.UnitUsd
	}

	ratio := modelRatio * groupRatio
	requestedCount := imageRequest.N
	if requestedCount <= 0 {
		requestedCount = 1
	}
	billedCount := requestedCount
	if meta.ChannelType == channeltype.Replicate && billedCount > 1 {
		billedCount = 1
	}
	billedCount = verbatimImageBilledCount(billedCount, clientImageN, bodyReencoded, usesStrictGPTImageTokenBilling(imageModel))
	// Strict GPT Image settlement prices the receipt with the request-start
	// token tariff; the default reservation below is priced from the same one.
	imageUsageConfig := resolveStrictGPTImageUsageConfig(imageModel, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	defaultImageFallback := false
	if megapixelCharge == nil && usesStrictGPTImageTokenBilling(imageModel) {
		rendered := strictGPTImageRenderedRequest(imageRequest, strictGPTImageClientValues{
			Size: clientImageSize, Quality: clientImageQuality, N: clientImageN,
		}, billedCount, bodyReencoded)
		// Hold, and charge without a usable receipt, the images the provider
		// is asked to render, whichever source prices each one.
		billedCount = rendered.Count
		if imagePriceUsd <= 0 {
			// The derived default prices output and prompt text only. An
			// edit's reference images are billed as image input tokens that no
			// published rule bounds, so an edit needs an explicit fallback.
			if imageRequest.IsEdit {
				return openai.ErrorWrapper(strictGPTImageEditFallbackError(), "image_billing_not_configured", http.StatusServiceUnavailable)
			}
			// Without an operator per-image fallback, reserve OpenAI's
			// calculator estimate for this request instead of refusing it.
			if strictGPTImageDefaultReservationAllowed(imageModel, channelModelConfigs, pricingAdaptor, meta.StartTime) {
				imagePriceUsd = strictGPTImageDefaultReservationUSD(imageModel, rendered.Size, rendered.Quality,
					len(imageRequest.Prompt), rendered.PartialImages, billedCount, imageUsageConfig)
				defaultImageFallback = imagePriceUsd > 0
			}
		}
		if defaultImageFallback {
			// Size/quality tier multipliers scale a configured per-image price;
			// the derived default already prices size and quality.
			imageCostRatio = 1
		}
		lg.Debug("strict GPT Image reservation basis",
			zap.String("model", imageModel), zap.String("size", rendered.Size),
			zap.String("quality", rendered.Quality), zap.Int("billed_n", billedCount),
			zap.Int("partial_images", rendered.PartialImages), zap.Bool("body_reencoded", bodyReencoded),
			zap.Bool("derived_default", defaultImageFallback), zap.Float64("per_image_usd", imagePriceUsd))
	}
	if err := validateStrictGPTImageBilling(imageModel, imagePriceUsd, imageCostRatio, groupRatio, billedCount); err != nil {
		return openai.ErrorWrapper(err, "image_billing_not_configured", http.StatusServiceUnavailable)
	}
	perImageBilling := imagePriceUsd > 0
	baseQuota := calculateImageBaseQuota(imagePriceUsd, ratio, imageCostRatio, groupRatio, billedCount)
	if meta.ChannelType == channeltype.SiliconFlow {
		// This native profile has a fixed per-image tariff. An unknown model
		// without an explicit tariff is not safe to bill at a token fallback.
		if imagePricingCfg == nil {
			return openai.ErrorWrapper(errors.New("configure an image tariff for this model"), "image_pricing_missing", http.StatusBadRequest)
		}
		baseQuota, err = decimalQuotaProduct(imagePriceUsd, billingratio.QuotaPerUsd, groupRatio, imageCostRatio, float64(billedCount))
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_image_pricing", http.StatusBadRequest)
		}
	}
	usedQuota := baseQuota
	tokenQuota := int64(0)
	tokenQuotaFloat := 0.0
	// A strict GPT Image settlement without a usable receipt is the operator
	// fallback, an estimate; finalizeImageQuota refines it from the receipt.
	estimateReason := ""
	if usesStrictGPTImageTokenBilling(imageModel) {
		estimateReason = labelStrictImageFallback(strictImageConfiguredFallbackReason, defaultImageFallback)
	}

	// Every paid image contract shares the same atomic owner/token admission.
	// Cached affordability alone must not authorize concurrent paid dispatch.
	preConsumedQuota, admissionErr := reservePaidRequestQuota(c, meta, usedQuota, "image")
	if admissionErr != nil {
		return admissionErr
	}
	if preConsumedQuota > 0 {
		// Billing audit safety net: track pre-consumed quota for audit reconciliation
		markPreConsumed(c, preConsumedQuota)
		defer billingAuditSafetyNet(c)

		// Record provisional consume log immediately so that every pre-consume
		// has an audit trail in the logs table.
		provisionalLogId := recordProvisionalLog(c, meta, visibleModelName, preConsumedQuota)
		c.Set(ctxkey.ProvisionalLogId, provisionalLogId)

		// Record provisional request cost
		quotaId := c.GetInt(ctxkey.Id)
		requestId := c.GetString(ctxkey.RequestId)
		if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, preConsumedQuota); err != nil {
			lg.Warn("record provisional user request cost failed", zap.Error(err))
		}
	}

	// do request
	resp, err := adaptor.DoRequest(c, meta, requestBody)
	if err != nil {
		// ErrorWrapper will log the error, so we don't need to log it here
		bgCtx, cancel := context.WithTimeout(gmw.BackgroundCtx(c), time.Minute)
		reconcileImageFailureBilling(c, bgCtx, meta.TokenId, preConsumedQuota,
			c.GetInt(ctxkey.ProvisionalLogId), "do_request_failed")
		cancel()
		return openai.ErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}

	var promptTokens, completionTokens int
	// Capture IDs from gin context before switching to a background context in defer
	requestId := c.GetString(ctxkey.RequestId)
	traceId := tracing.GetTraceID(c)
	provLogID := c.GetInt(ctxkey.ProvisionalLogId)
	// NOTE: This image post-billing/refund runs in a SYNCHRONOUS defer — it executes on the
	// request goroutine, inside the handler call stack, BEFORE ServeHTTP returns and gin
	// recycles c via sync.Pool. It is therefore NOT the async-goroutine race class the
	// proposal addresses (docs/proposals/archive/20260608_relay-billing-async-sync-race-fixes.md):
	// reading c here is safe. gmw.BackgroundCtx(c) is used only to DETACH the DB writes from
	// request-context cancellation (a client disconnect must not abort the refund), not to
	// hand c to a goroutine. Do NOT copy this pattern into a `go func`/GoCritical — there it
	// would be a use-after-return; use detachForBilling(c)/goDetachedBillingWork instead.
	defer func() {
		bgCtx, cancel := context.WithTimeout(gmw.BackgroundCtx(c), time.Minute)
		defer cancel()

		if imageResponseRequiresFailureReconciliation(resp) || c.GetBool(relayadaptor.ImageReceiptRejectedKey) {
			if resp != nil {
				recordUpstreamClientRejection(c, resp.StatusCode)
			}
			reconcileImageFailureBilling(c, bgCtx, meta.TokenId, preConsumedQuota, provLogID, "upstream_http_error")
			return
		}

		// A 2xx receipt is settled as accepted, paid provider work even when the
		// adaptor then fails to decode or deliver it. Mark the settlement before it
		// runs so the relay retry loop never replays this attempt on another
		// channel, which would also refund this settled charge as an abandoned
		// hold. The marker is only consulted after a failed attempt.
		c.Set(responseSettlementKey, true)

		// Post-billing: reconcile pre-consumed quota with actual usage
		// A token-only quote is refundable prepayment, not an earned render fee.
		quotaDelta := usedQuota - preConsumedQuota
		if perImageBilling {
			quotaDelta = imagePostConsumeDelta(imageModel, usedQuota, preConsumedQuota)
		}
		err := model.SettleConsumedTokenQuota(bgCtx, meta.TokenId, meta.UserId, quotaDelta)
		if err != nil {
			// Keep the provisional audit rather than claim an unpaid receipt settled.
			// The existing safety net retains possibly accepted work for recovery.
			lg.Error("CRITICAL BILLING AUDIT: image receipt settlement failed",
				zap.String("request_id", requestId), zap.Int("user_id", meta.UserId),
				zap.Int("token_id", meta.TokenId), zap.Int64("observed_quota", usedQuota),
				zap.Int64("held_quota", preConsumedQuota), zap.Error(err))
			return
		}
		markBillingReconciled(c)
		err = model.CacheUpdateUserQuota(bgCtx, meta.UserId)
		if err != nil {
			lg.Error("error update user quota cache", zap.Error(err))
		}
		if usedQuota >= 0 {
			if estimateReason == "" && megapixelCharge != nil {
				estimateReason = megapixelCharge.EstimateReason
			}
			tokenName := c.GetString(ctxkey.TokenName)
			logContent := formatImageBillingLog(imageBillingLogParams{
				OriginModel:     visibleModelName,
				Model:           visibleModelName,
				PricedModel:     imageModel,
				Size:            imageRequest.Size,
				Quality:         imageRequest.Quality,
				RequestCount:    requestedCount,
				BilledCount:     billedCount,
				ImagePriceUsd:   imagePriceUsd,
				ImageTier:       imageCostRatio,
				DefaultFallback: defaultImageFallback,
				BaseQuota:       baseQuota,
				TokenQuota:      tokenQuota,
				TokenQuotaFloat: tokenQuotaFloat,
				TotalQuota:      usedQuota,
				GroupRatio:      groupRatio,
				ModelRatio:      modelRatio,
				EstimateReason:  estimateReason,
				MegapixelDetail: formatImageMegapixelDetail(megapixelCharge) + togetherImage.logDetail(),
			})
			logMetadata := billingEstimateMetadata(nil, estimateReason)
			// Reconcile provisional log if one exists, otherwise create a new log entry.
			elapsedTime := helper.CalcElapsedTime(meta.StartTime)
			if provLogID > 0 {
				if err := model.ReconcileConsumeLog(bgCtx, provLogID, usedQuota,
					logContent, promptTokens, completionTokens,
					elapsedTime, logMetadata); err != nil {
					lg.Error("failed to reconcile provisional log, falling back to new log entry",
						zap.Error(err), zap.Int("provisional_log_id", provLogID))
					model.RecordConsumeLog(bgCtx, &model.Log{
						UserId:           meta.UserId,
						UserUUID:         model.StringPtrIfNotEmpty(meta.UserUUID),
						ChannelId:        meta.ChannelId,
						ChannelUUID:      model.StringPtrIfNotEmpty(meta.ChannelUUID),
						PromptTokens:     promptTokens,
						CompletionTokens: completionTokens,
						ModelName:        visibleModelName,
						TokenName:        tokenName,
						TokenUUID:        model.StringPtrIfNotEmpty(meta.TokenUUID),
						Quota:            int(usedQuota),
						Content:          logContent,
						ElapsedTime:      elapsedTime,
						RequestId:        requestId,
						TraceId:          traceId,
						Metadata:         logMetadata,
					})
				}
			} else {
				model.RecordConsumeLog(bgCtx, &model.Log{
					UserId:           meta.UserId,
					UserUUID:         model.StringPtrIfNotEmpty(meta.UserUUID),
					ChannelId:        meta.ChannelId,
					ChannelUUID:      model.StringPtrIfNotEmpty(meta.ChannelUUID),
					PromptTokens:     promptTokens,
					CompletionTokens: completionTokens,
					ModelName:        visibleModelName,
					TokenName:        tokenName,
					TokenUUID:        model.StringPtrIfNotEmpty(meta.TokenUUID),
					Quota:            int(usedQuota),
					Content:          logContent,
					ElapsedTime:      elapsedTime,
					RequestId:        requestId,
					TraceId:          traceId,
					Metadata:         logMetadata,
				})
			}
			model.UpdateUserUsedQuotaAndRequestCountWithContext(bgCtx, meta.UserId, usedQuota)
			channelId := c.GetInt(ctxkey.ChannelId)
			model.UpdateChannelUsedQuotaWithContext(bgCtx, channelId, usedQuota)

			// Reconcile request cost with final usedQuota (override provisional value if any)
			if err := model.UpdateUserRequestCostQuotaByRequestID(
				c.GetInt(ctxkey.Id),
				c.GetString(ctxkey.RequestId),
				usedQuota,
			); err != nil {
				lg.Error("update user request cost failed", zap.Error(err))
			}
		}
	}()

	// do response
	usage, respErr := adaptor.DoResponse(c, resp, meta)
	usage = annotateImageStreamUsage(c, usage, billedCount, requestedPartialImages(imageRequest))
	if respErr != nil {
		// If upstream already responded and usage is available but the client canceled (write failed),
		// compute usedQuota here so the logging goroutine can record requestId and cost.
		if usage != nil {
			promptTokens = usage.PromptTokens
			completionTokens = usage.CompletionTokens
			summary := finalizeImageQuota(baseQuota, perImageBilling, imageModel, meta.ActualModelName, usage, groupRatio, imageUsageConfig)
			tokenQuota = summary.TokenQuota
			tokenQuotaFloat = summary.TokenQuotaFloat
			usedQuota = summary.TotalQuota
			estimateReason = labelStrictImageFallback(summary.EstimateReason, defaultImageFallback)
		}
		return respErr
	}

	if usage != nil {
		promptTokens = usage.PromptTokens
		completionTokens = usage.CompletionTokens

		// Reconcile provider usage using the model-specific render/reservation policy.
		summary := finalizeImageQuota(baseQuota, perImageBilling, imageModel, meta.ActualModelName, usage, groupRatio, imageUsageConfig)
		tokenQuota = summary.TokenQuota
		tokenQuotaFloat = summary.TokenQuotaFloat
		usedQuota = summary.TotalQuota
		estimateReason = labelStrictImageFallback(summary.EstimateReason, defaultImageFallback)
	}

	return nil
}

// reconcileImageFailureBilling settles image billing after an upstream or
// transport failure. Parameters: c is the live request context, bgCtx is a
// detached database context, tokenID identifies the charged token,
// preConsumedQuota is the provisional debit, provisionalLogID identifies its
// audit row, and reason labels the failure. Returns: none; persistence errors are
// logged for manual reconciliation.
func reconcileImageFailureBilling(
	c *gin.Context,
	bgCtx context.Context,
	tokenID int,
	preConsumedQuota int64,
	provisionalLogID int,
	reason string,
) {
	lg := gmw.GetLogger(c)
	markBillingReconciled(c)

	finalQuota := int64(0)
	requestCost := int64(0)
	logContent := "request failed, refunded"
	if reason == "upstream_http_error" {
		logContent = "upstream error, refunded"
	}
	if preConsumedQuota > 0 {
		if shouldSkipPreConsumedRefund(c) && !c.GetBool(relayadaptor.ImageReceiptRejectedKey) {
			finalQuota = preConsumedQuota
			requestCost = preConsumedQuota
			logContent = "request failed, charge retained after forwarding"
			if reason == "upstream_http_error" {
				logContent = "upstream error, charge retained after forwarding"
			}
			lg.Warn("skip pre-consumed refund to prevent underbilling",
				zap.Int64("pre_consumed_quota", preConsumedQuota),
				zap.String("reason", reason),
			)
		} else if err := model.PostConsumeTokenQuota(bgCtx, tokenID, -preConsumedQuota); err != nil {
			finalQuota = preConsumedQuota
			requestCost = preConsumedQuota
			logContent = "request failed, refund failed; charge retained"
			if reason == "upstream_http_error" {
				logContent = "upstream error, refund failed; charge retained"
			}
			lg.Error("CRITICAL BILLING AUDIT: image upstream error refund failed",
				zap.Error(err),
				zap.Int64("pre_consumed_quota", preConsumedQuota),
			)
		}
	}

	if provisionalLogID > 0 {
		if err := model.ReconcileConsumeLog(bgCtx, provisionalLogID, finalQuota,
			logContent, 0, 0, 0, nil); err != nil {
			lg.Warn("failed to reconcile provisional image log on upstream error",
				zap.Error(err), zap.Int("provisional_log_id", provisionalLogID))
		}
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(
		c.GetInt(ctxkey.Id),
		c.GetString(ctxkey.RequestId),
		requestCost,
	); err != nil {
		lg.Warn("failed to reconcile image request cost on upstream error", zap.Error(err))
	}
}

// imageBillingLogParams captures the attributes required to build a user-facing billing log entry for image requests.
type imageBillingLogParams struct {
	OriginModel string
	Model       string
	// PricedModel is the mapped provider model billing priced; it selects the
	// strict GPT Image log format when Model is a client-visible alias. Empty
	// means Model.
	PricedModel     string
	Size            string
	Quality         string
	RequestCount    int
	BilledCount     int
	ImagePriceUsd   float64
	ImageTier       float64
	BaseQuota       int64
	TokenQuota      int64
	TokenQuotaFloat float64
	TotalQuota      int64
	GroupRatio      float64
	ModelRatio      float64
	// EstimateReason labels a charge that is not an exact provider price.
	EstimateReason string
	// DefaultFallback reports that a strict GPT Image reservation/fallback was
	// derived from OpenAI's token calculator rather than configured.
	DefaultFallback bool
	// MegapixelDetail lists the billed megapixels of an opt-in megapixel tariff.
	MegapixelDetail string
}

// formatImageBillingLog renders a concise billing summary including size, quality, pricing tiers, and token costs.
func formatImageBillingLog(params imageBillingLogParams) string {
	var builder strings.Builder
	builder.Grow(256)
	builder.WriteString("image")

	modelName := params.Model
	if modelName == "" {
		modelName = "unknown"
	}
	builder.WriteString(" model=")
	builder.WriteString(modelName)
	if params.OriginModel != "" && params.OriginModel != modelName {
		builder.WriteString(" origin_model=")
		builder.WriteString(params.OriginModel)
	}
	if params.Size != "" {
		builder.WriteString(" size=")
		builder.WriteString(params.Size)
	}
	if params.Quality != "" {
		builder.WriteString(" quality=")
		builder.WriteString(params.Quality)
	}
	fmt.Fprintf(&builder, " requested_n=%d billed_n=%d", params.RequestCount, params.BilledCount)

	totalUsd := float64(params.TotalQuota) / billingratio.QuotaPerUsd
	fmt.Fprintf(&builder, " total_usd=%.4f", totalUsd)
	fmt.Fprintf(&builder, " group_rate=%.2f", params.GroupRatio)

	pricedModel := params.PricedModel
	if pricedModel == "" {
		pricedModel = params.Model
	}
	if usesStrictGPTImageTokenBilling(pricedModel) {
		source := "provider_tokens"
		switch {
		case params.TokenQuota == 0:
			source = "configured_fallback"
			if params.DefaultFallback {
				source = "default_fallback"
			}
		case params.EstimateReason == strictImageModalityUpperBoundReason,
			params.EstimateReason == strictImageIncompleteReceiptReason,
			params.EstimateReason == imageStreamReceiptsSummedReason:
			source = "provider_tokens_upper_bound"
		}
		fmt.Fprintf(&builder, " billing_source=%s reserved_usd=%.4f fallback_unit_usd=%.4f",
			source, float64(params.BaseQuota)/billingratio.QuotaPerUsd, params.ImagePriceUsd*params.ImageTier)
	} else if params.ImagePriceUsd > 0 {
		unitUsd := params.ImagePriceUsd * params.ImageTier
		baseUsd := float64(params.BaseQuota) / billingratio.QuotaPerUsd
		fmt.Fprintf(&builder, " unit_usd=%.4f tier=%.2f base_usd=%.4f", unitUsd, params.ImageTier, baseUsd)
		builder.WriteString(params.MegapixelDetail)
	} else if params.ModelRatio > 0 {
		fmt.Fprintf(&builder, " model_ratio=%.4f", params.ModelRatio)
	}

	if params.TokenQuota > 0 {
		tokenUsd := float64(params.TokenQuota) / billingratio.QuotaPerUsd
		fmt.Fprintf(&builder, " token_usd=%.4f", tokenUsd)
	} else if params.TokenQuotaFloat > 0 {
		tokenUsd := params.TokenQuotaFloat / billingratio.QuotaPerUsd
		fmt.Fprintf(&builder, " token_usd=%.4f", tokenUsd)
	}

	return builder.String()
}
