package controller

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/asyncvideo"
	"github.com/Laisky/one-api/relay/billing"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// RelayVideoHelper handles OpenAI /v1/videos requests, performing quota accounting
// based on per-second pricing while proxying the raw payload to the upstream channel.
func RelayVideoHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	if c.Request.Method != http.MethodPost {
		if strings.TrimSuffix(c.Request.URL.Path, "/") == "/v1/videos" {
			return openai.ErrorWrapper(errors.New("owner-scoped legacy video collections are not supported"), "unsupported_video_collection", http.StatusNotImplemented)
		}
		// Task ownership and channel binding are checked by BindAsyncTaskChannel
		// on the video routes. Retrieval/deletion does not create another paid job;
		// it must not be confused with the public arbitrary-target proxy endpoint.
		return relayUnmeteredRequest(c)
	}

	lg := gmw.GetLogger(c)
	meta := metalib.GetByContext(c)

	// Duration aliases accept the documented string form and the legacy number;
	// invalid or conflicting durations are refused here, before any reservation.
	videoRequest, decodeErr := decodeVideoRequest(c)
	if decodeErr != nil {
		return decodeErr
	}

	originalRequestedModel := strings.TrimSpace(videoRequest.Model)
	if originalRequestedModel == "" {
		if raw := strings.TrimSpace(c.GetString(ctxkey.RequestModel)); raw != "" {
			videoRequest.Model = raw
			lg.Debug("video request missing model, reusing context model",
				zap.String("resolved_model", videoRequest.Model))
		} else {
			videoRequest.Model = "sora-2"
			lg.Debug("video request missing model, using default",
				zap.String("resolved_model", videoRequest.Model))
		}
		originalRequestedModel = videoRequest.Model
	}

	meta.OriginModelName = videoRequest.Model
	meta.ActualModelName = metalib.GetMappedModelName(videoRequest.Model, meta.ModelMapping)
	meta.EnsureActualModelName(videoRequest.Model)
	videoRequest.Model = meta.ActualModelName
	metalib.Set2Context(c, meta)

	ad := relay.GetAdaptor(meta.APIType)
	if ad == nil {
		return openai.ErrorWrapper(errors.Errorf("invalid api type: %d", meta.APIType), "invalid_api_type", http.StatusBadRequest)
	}
	ad.Init(meta)
	if _, durable := ad.(asyncvideo.Provider); durable {
		return openai.ErrorWrapper(errors.New("native async video requires the durable task controller"), "unsupported_video_protocol", http.StatusBadRequest)
	}

	inputImages := 0
	if preparer, ok := ad.(adaptor.VideoRequestPreparer); ok {
		var err error
		inputImages, err = preparer.PrepareVideoRequest(c, videoRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_video_request", http.StatusBadRequest)
		}
	}

	requestSnapshot := map[string]any{
		"model":        originalRequestedModel,
		"input_images": inputImages,
	}
	if trimmedPrompt := strings.TrimSpace(videoRequest.Prompt); trimmedPrompt != "" {
		runes := []rune(trimmedPrompt)
		if len(runes) > 512 {
			trimmedPrompt = string(runes[:512])
		}
		requestSnapshot["prompt"] = trimmedPrompt
	}
	if seconds := videoRequest.RequestedDurationSeconds(); seconds > 0 {
		requestSnapshot["duration_seconds"] = seconds
	}
	if resolution := videoRequest.RequestedResolution(); resolution != "" {
		requestSnapshot["resolution"] = resolution
	}
	if remix := strings.TrimSpace(videoRequest.RemixID); remix != "" {
		requestSnapshot["remix_id"] = remix
	}
	if reference := strings.TrimSpace(videoRequest.ReferenceID); reference != "" {
		requestSnapshot["reference_id"] = reference
	}
	requestSnapshot["method"] = c.Request.Method
	requestSnapshot["path"] = c.Request.URL.Path
	c.Set(ctxkey.AsyncTaskRequestMetadata, requestSnapshot)

	durationSeconds := videoRequest.RequestedDurationSeconds()

	var channelModelConfigs map[string]model.ModelConfigLocal
	if channelModel, ok := c.Get(ctxkey.ChannelModel); ok {
		if channel, ok := channelModel.(*model.Channel); ok {
			channelModelConfigs = channel.GetModelPriceConfigsWithContext(gmw.Ctx(c))
		}
	}

	pricingAdaptor := resolvePricingAdaptor(meta)
	// pricing.ResolveTariff, the tariff oracle the display parity tests quote
	// against, selects the unit with the same resolver.
	tariff := pricing.ResolveVideoTariff(meta.ActualModelName, channelModelConfigs, pricingAdaptor, meta.StartTime)

	billed := billedGroupFor(c, meta)
	groupRatio := billed.Ratio

	// Per-call video models (e.g. Zhipu Vidu) are billed as a flat price per
	// invocation. The upstream fixes the clip duration, so the client is not
	// required to send `seconds` for these models.
	var perCallQuota *int64
	switch {
	case tariff.PerCall != nil:
		value, err := decimalQuotaRate(1000, tariff.PerCall.UsdPerThousandCalls, billingratio.QuotaPerUsd, groupRatio)
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_video_pricing", http.StatusBadRequest)
		}
		perCallQuota = &value
	case tariff.QuotaPerCall != 0:
		// A scalar administrator override for a per-call model is quota/call.
		value, err := decimalQuotaProduct(tariff.QuotaPerCall, groupRatio)
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_video_pricing", http.StatusBadRequest)
		}
		perCallQuota = &value
	}

	var videoPricing *adaptor.VideoPricingConfig
	var multiplier adaptor.VideoMultiplier
	logContent := ""
	usedQuota := int64(0)
	if perCallQuota != nil {
		usedQuota = *perCallQuota
		logContent = billed.audit(fmt.Sprintf("video per-call quota %d, group rate %.2f", usedQuota, billed.Group))
	} else {
		if durationSeconds <= 0 {
			return openai.ErrorWrapper(errors.New("seconds must be positive for video generation"), "invalid_video_duration", http.StatusBadRequest)
		}
		videoPricing = tariff.PerSecond
		if !hasVideoPrice(videoPricing) {
			return openai.ErrorWrapper(errors.Errorf("video pricing missing for model %s", meta.ActualModelName), "video_pricing_missing", http.StatusBadRequest)
		}
		multiplier = videoRequestMultiplier(c, videoPricing, videoRequest, groupRatio)
		var quotaErr error
		usedQuota, quotaErr = videoQuota(videoPricing.PerSecondUsd, multiplier.Value, durationSeconds, videoPricing.InputImageUsd, inputImages, groupRatio)
		if quotaErr != nil {
			return openai.ErrorWrapper(quotaErr, "invalid_video_pricing", http.StatusBadRequest)
		}
		logContent = billed.audit(fmt.Sprintf("video seconds %.2f, usd %.3f, multiplier %.2f, input images %d at usd %.4f, group rate %.2f", durationSeconds, videoPricing.PerSecondUsd, multiplier.Value, inputImages, videoPricing.InputImageUsd, billed.Group))
	}

	tokenId := c.GetInt(ctxkey.TokenId)
	userId := meta.UserId
	channelId := meta.ChannelId
	tokenName := meta.TokenName

	preConsumedQuota, reserveErr := reservePaidRequestQuota(c, meta, usedQuota, "video_preconsume")
	if reserveErr != nil {
		return reserveErr
	}
	if preConsumedQuota > 0 {
		markPreConsumed(c, preConsumedQuota)
		defer billingAuditSafetyNet(c)
		provisionalLogId := recordProvisionalLog(c, meta, userVisibleModelName(meta, videoRequest.Model), preConsumedQuota)
		c.Set(ctxkey.ProvisionalLogId, provisionalLogId)
	}

	succeed := false
	// uncertainReason is set when a failed creation may still have left a paid job at
	// the provider. The reservation is then charged with this label.
	uncertainReason := ""
	requestId := c.GetString(ctxkey.RequestId)
	traceId := tracing.GetTraceID(c)
	provLogID := c.GetInt(ctxkey.ProvisionalLogId)

	defer func() {
		if !succeed && uncertainReason == "" {
			markBillingReconciled(c)
			if preConsumedQuota > 0 {
				goVideoRollbackPreConsumed(c, tokenId, preConsumedQuota)
			}
			if provLogID > 0 {
				if err := model.ReconcileConsumeLog(gmw.BackgroundCtx(c), provLogID, 0,
					"refunded: upstream error", 0, 0, 0, nil); err != nil {
					lg.Warn("failed to reconcile provisional log on error",
						zap.Error(err), zap.Int("provisional_log_id", provLogID))
				}
			}
			if usedQuota > 0 {
				if err := model.UpdateUserRequestCostQuotaByRequestID(userId, requestId, 0); err != nil {
					lg.Warn("update user request cost failed", zap.Error(err))
				}
			}
			return
		}

		quotaDelta := usedQuota - preConsumedQuota
		estimateReason := cmp.Or(uncertainReason, multiplier.EstimateReason)
		if usedQuota <= 0 {
			estimateReason = "" // a free group has no charge to estimate
		}
		if !succeed {
			// The answer is an error, so nothing else marks this attempt as charged.
			markBillingReconciled(c)
			c.Set(responseSettlementKey, true)
			lg.Warn("video creation failed after the provider may have accepted it; the reservation is charged",
				zap.Int64("retained_quota", usedQuota), zap.String("billing_estimate_reason", estimateReason))
		}
		entry := &model.Log{
			UserId:      userId,
			UserUUID:    model.StringPtrIfNotEmpty(meta.UserUUID),
			ChannelId:   channelId,
			ChannelUUID: model.StringPtrIfNotEmpty(meta.ChannelUUID),
			ModelName:   userVisibleModelName(meta, meta.ActualModelName),
			TokenName:   tokenName,
			TokenUUID:   model.StringPtrIfNotEmpty(meta.TokenUUID),
			Quota:       int(usedQuota),
			Content:     logContent,
			RequestId:   requestId,
			TraceId:     traceId,
			ElapsedTime: helper.CalcElapsedTime(meta.StartTime),
			Metadata:    billingEstimateMetadata(billed.metadata(nil), estimateReason),
		}

		bgctx, cancel := context.WithTimeout(detachForBilling(c), time.Minute)
		defer cancel()
		graceful.GoCritical(bgctx, "videoPostConsume", func(cctx context.Context) {
			billing.PostConsumeQuotaWithLog(cctx, tokenId, quotaDelta, usedQuota, entry, provLogID)
		})

		if err := model.UpdateUserRequestCostQuotaByRequestID(userId, requestId, usedQuota); err != nil {
			lg.Error("update user request cost failed", zap.Error(err))
		}
	}()

	rawBody, err := common.GetRequestBody(c)
	if err != nil {
		return openai.ErrorWrapper(err, "get_request_body_failed", http.StatusInternalServerError)
	}

	bodyBytes := rawBody
	// Map the forwarded body exactly when the typed request was decoded from it as JSON.
	jsonBody := common.IsJSONRequestBody(c, rawBody)
	if meta.OriginModelName != meta.ActualModelName && jsonBody {
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(rawBody, &payload); err != nil {
			return openai.ErrorWrapper(errors.Wrap(err, "unmarshal video request for model mapping"), "invalid_video_request", http.StatusBadRequest)
		}
		encodedModel, err := json.Marshal(meta.ActualModelName)
		if err != nil {
			return openai.ErrorWrapper(errors.Wrap(err, "encode mapped video model"), "invalid_video_request", http.StatusBadRequest)
		}
		payload["model"] = encodedModel
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return openai.ErrorWrapper(errors.Wrap(err, "marshal video request after mapping"), "invalid_video_request", http.StatusInternalServerError)
		}
		c.Set(ctxkey.KeyRequestBody, bodyBytes)
		rawBody = bodyBytes
	} else if meta.OriginModelName != meta.ActualModelName {
		lg.Warn("model mapping for non-JSON video request not applied", zap.String("content_type", c.GetHeader("Content-Type")))
	}

	requestBody := bytes.NewBuffer(bodyBytes)
	c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	resp, err := ad.DoRequest(c, meta, requestBody)
	if err != nil {
		if c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) && !adaptor.RequestNotSent(c) {
			uncertainReason = "video_creation_connection_lost"
		}
		return openai.ErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}

	usage, respErr := ad.DoResponse(c, resp, meta)
	_ = usage // video responses currently do not return usage metrics
	if c.GetBool(adaptor.AsyncVideoAcceptedKey) {
		// Accepted jobs remain billable even if writing the response to a
		// disconnected client fails. The provider has accepted the paid work.
		succeed = true
		markBillingReconciled(c)
	}
	if respErr != nil {
		if !succeed && !ProviderRejectedVideoCreation(respErr) && !adaptor.ProviderReportedFailure(c) {
			uncertainReason = "video_creation_outcome_unknown"
		}
		return respErr
	}

	succeed = true
	markBillingReconciled(c)
	return nil
}

// videoRollbackGateForTest, when non-nil, blocks the rollback goroutine spawned by
// goVideoRollbackPreConsumed until the channel is closed. videoRollbackObservedCtxErrForTest,
// when non-nil, records the context error observed by the rollback goroutine before it
// performs the refund DB write. Both are test seams to verify the rollback goroutine runs
// on a non-cancelled context after the request context is cancelled; they are always nil in
// production builds.
var videoRollbackGateForTest chan struct{}
var videoRollbackObservedCtxErrForTest func(error)

// goVideoRollbackPreConsumed refunds the pre-consumed quota of a failed video request.
// It delegates to the shared goRollbackPreConsumed, which runs on a detached, c-free
// context (see that function for why). The test seams are snapshotted here on the
// request goroutine and passed by value.
func goVideoRollbackPreConsumed(c *gin.Context, tokenId int, quotaToReturn int64) {
	goRollbackPreConsumed(c, "videoRollbackPreConsumed", tokenId, quotaToReturn,
		videoRollbackGateForTest, videoRollbackObservedCtxErrForTest)
}

func convertVideoLocalToAdaptor(local *model.VideoPricingLocal) *adaptor.VideoPricingConfig {
	if local == nil {
		return nil
	}
	cfg := &adaptor.VideoPricingConfig{
		PerSecondUsd:   local.PerSecondUsd,
		InputImageUsd:  local.InputImageUsd,
		BaseResolution: local.BaseResolution,
	}
	if len(local.ResolutionMultipliers) > 0 {
		cfg.ResolutionMultipliers = make(map[string]float64, len(local.ResolutionMultipliers))
		maps.Copy(cfg.ResolutionMultipliers, local.ResolutionMultipliers)
	}
	return cfg
}
