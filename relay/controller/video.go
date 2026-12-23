package controller

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/asyncvideo"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// videoJob is one synchronous video creation, prepared for its channel.
type videoJob struct {
	meta     *metalib.Meta
	provider adaptor.Adaptor
	request  *relaymodel.VideoRequest
	// inputImages is the number of uploaded or referenced images that are billed.
	inputImages int

	billed billedGroup
	quote  int64
	// content is the text of the consume log and estimateReason labels a quote at the
	// model's highest resolution price.
	content, estimateReason string
}

// prepareVideo decodes the request and binds it to the channel's provider. Parameters: c is
// the request context and m the attempt, which gets the model names. Returns: the job, or a
// refusal.
func prepareVideo(c *gin.Context, m *metalib.Meta) (*videoJob, *relaymodel.ErrorWithStatusCode) {
	// Duration aliases accept the documented string form and the legacy number;
	// invalid or conflicting durations are refused here, before any reservation.
	request, refusal := decodeVideoRequest(c)
	if refusal != nil {
		return nil, refusal
	}
	if strings.TrimSpace(request.Model) == "" {
		request.Model = cmp.Or(strings.TrimSpace(c.GetString(ctxkey.RequestModel)), "sora-2")
		gmw.GetLogger(c).Debug("video request missing model, using the context model or the default",
			zap.String("resolved_model", request.Model))
	}
	m.OriginModelName = request.Model
	m.ActualModelName = metalib.GetMappedModelName(request.Model, m.ModelMapping)
	m.EnsureActualModelName(request.Model)
	request.Model = m.ActualModelName
	metalib.Set2Context(c, m)

	provider := relay.GetAdaptor(m.APIType)
	if provider == nil {
		return nil, openai.ErrorWrapper(errors.Errorf("invalid api type: %d", m.APIType), "invalid_api_type", http.StatusBadRequest)
	}
	provider.Init(m)
	if _, durable := provider.(asyncvideo.Provider); durable {
		return nil, openai.ErrorWrapper(errors.New("native async video requires the durable task controller"), "unsupported_video_protocol", http.StatusBadRequest)
	}
	job := &videoJob{meta: m, provider: provider, request: request}
	if preparer, ok := provider.(adaptor.VideoRequestPreparer); ok {
		var err error
		if job.inputImages, err = preparer.PrepareVideoRequest(c, request); err != nil {
			return nil, openai.ErrorWrapper(err, "invalid_video_request", http.StatusBadRequest)
		}
	}
	return job, nil
}

// describe stores what the client asked for, for the record of the asynchronous task.
// Parameter c is the request context. It returns nothing.
func (j *videoJob) describe(c *gin.Context) {
	snapshot := map[string]any{
		"model":        strings.TrimSpace(j.meta.OriginModelName),
		"input_images": j.inputImages,
		"method":       c.Request.Method,
		"path":         c.Request.URL.Path,
	}
	prompt := strings.TrimSpace(j.request.Prompt)
	if runes := []rune(prompt); len(runes) > 512 {
		prompt = string(runes[:512])
	}
	for key, value := range map[string]string{
		"prompt":       prompt,
		"resolution":   j.request.RequestedResolution(),
		"remix_id":     strings.TrimSpace(j.request.RemixID),
		"reference_id": strings.TrimSpace(j.request.ReferenceID),
	} {
		if value != "" {
			snapshot[key] = value
		}
	}
	if seconds := j.request.RequestedDurationSeconds(); seconds > 0 {
		snapshot["duration_seconds"] = seconds
	}
	c.Set(ctxkey.AsyncTaskRequestMetadata, snapshot)
}

// price quotes the request, per call or per second. Parameter c holds the channel's
// prices. Returns: a refusal of a request without a usable price, or nil.
func (j *videoJob) price(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	_, configs := getChannelModelPricingFromContext(c)
	// pricing.ResolveTariff, the tariff oracle the display parity tests quote
	// against, selects the unit with the same resolver.
	tariff := pricing.ResolveVideoTariff(j.meta.ActualModelName, configs, resolvePricingAdaptor(j.meta), j.meta.StartTime)
	j.billed = billedGroupFor(c, j.meta)
	invalid := func(err error) *relaymodel.ErrorWithStatusCode {
		return openai.ErrorWrapper(err, "invalid_video_pricing", http.StatusBadRequest)
	}
	var err error
	if tariff.PerCall != nil || tariff.QuotaPerCall != 0 {
		// The provider fixes the clip duration of a model with a flat price (e.g. Zhipu
		// Vidu), so the client need not send `seconds`.
		if tariff.PerCall != nil {
			j.quote, err = decimalQuotaRate(1000, tariff.PerCall.UsdPerThousandCalls, billingratio.QuotaPerUsd, j.billed.Ratio)
		} else {
			// A scalar administrator override for a per-call model is quota/call.
			j.quote, err = decimalQuotaProduct(tariff.QuotaPerCall, j.billed.Ratio)
		}
		if err != nil {
			return invalid(err)
		}
		j.content = j.billed.audit(fmt.Sprintf("video per-call quota %d, group rate %.2f", j.quote, j.billed.Group))
		return nil
	}
	seconds, rate := j.request.RequestedDurationSeconds(), tariff.PerSecond
	if seconds <= 0 {
		return openai.ErrorWrapper(errors.New("seconds must be positive for video generation"), "invalid_video_duration", http.StatusBadRequest)
	}
	if !hasVideoPrice(rate) {
		return openai.ErrorWrapper(errors.Errorf("video pricing missing for model %s", j.meta.ActualModelName), "video_pricing_missing", http.StatusBadRequest)
	}
	multiplier := videoRequestMultiplier(c, rate, j.request, j.billed.Ratio)
	j.quote, err = videoQuota(rate.PerSecondUsd, multiplier.Value, seconds, rate.InputImageUsd, j.inputImages, j.billed.Ratio)
	if err != nil {
		return invalid(err)
	}
	j.estimateReason = multiplier.EstimateReason
	j.content = j.billed.audit(fmt.Sprintf("video seconds %.2f, usd %.3f, multiplier %.2f, input images %d at usd %.4f, group rate %.2f",
		seconds, rate.PerSecondUsd, multiplier.Value, j.inputImages, rate.InputImageUsd, j.billed.Group))
	return nil
}

// mapBody writes the mapped model into the body of the request, which a typed request that
// was decoded from JSON allows. Parameter c is the request context, whose body is replaced.
// Returns: the body for the provider, or a relay error.
func (j *videoJob) mapBody(c *gin.Context) ([]byte, *relaymodel.ErrorWithStatusCode) {
	body, err := common.GetRequestBody(c)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "get_request_body_failed", http.StatusInternalServerError)
	}
	if j.meta.OriginModelName == j.meta.ActualModelName {
		return body, nil
	}
	if !common.IsJSONRequestBody(c, body) {
		gmw.GetLogger(c).Warn("model mapping for non-JSON video request not applied", zap.String("content_type", c.GetHeader("Content-Type")))
		return body, nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, openai.ErrorWrapper(errors.Wrap(err, "unmarshal video request for model mapping"), "invalid_video_request", http.StatusBadRequest)
	}
	if payload["model"], err = json.Marshal(j.meta.ActualModelName); err != nil {
		return nil, openai.ErrorWrapper(errors.Wrap(err, "encode mapped video model"), "invalid_video_request", http.StatusBadRequest)
	}
	if body, err = json.Marshal(payload); err != nil {
		return nil, openai.ErrorWrapper(errors.Wrap(err, "marshal video request after mapping"), "invalid_video_request", http.StatusInternalServerError)
	}
	c.Set(ctxkey.KeyRequestBody, body)
	return body, nil
}

// settle disposes of the reservation of a finished creation. Parameters: c is the attempt's
// context, held the reservation, accepted whether the provider took the job, and uncertain
// why a failed creation may still have left a paid job there, empty when it cannot. An
// accepted or uncertain job is charged and any other is refunded. It returns nothing.
func (j *videoJob) settle(c *gin.Context, held int64, accepted bool, uncertain string) {
	lg, m := gmw.GetLogger(c), j.meta
	if !accepted && uncertain == "" {
		markBillingReconciled(c)
		goRollbackPreConsumed(c, "videoRollbackPreConsumed", m.TokenId, held)
		if id := c.GetInt(ctxkey.ProvisionalLogId); id > 0 {
			if err := model.ReconcileConsumeLog(gmw.BackgroundCtx(c), id, 0, "refunded: upstream error", 0, 0, 0, nil); err != nil {
				lg.Warn("failed to reconcile provisional log on error", zap.Error(err), zap.Int("provisional_log_id", id))
			}
		}
		if j.quote > 0 {
			if err := model.UpdateUserRequestCostQuotaByRequestID(m.UserId, c.GetString(ctxkey.RequestId), 0); err != nil {
				lg.Warn("update user request cost failed", zap.Error(err))
			}
		}
		return
	}

	estimateReason := cmp.Or(uncertain, j.estimateReason)
	if j.quote <= 0 {
		estimateReason = "" // a free group has no charge to estimate
	}
	if !accepted {
		// The answer is an error, so nothing else marks this attempt as charged.
		markBillingReconciled(c)
		c.Set(responseSettlementKey, true)
		lg.Warn("video creation failed after the provider may have accepted it; the reservation is charged",
			zap.Int64("retained_quota", j.quote), zap.String("billing_estimate_reason", estimateReason))
	}
	detached := detachForBilling(c)
	entry := newConsumeLog(detached, m, userVisibleModelName(m, m.ActualModelName))
	entry.Content, entry.Metadata = j.content, billingEstimateMetadata(j.billed.metadata(nil), estimateReason)
	goDetachedBillingWork(detached, "videoPostConsume", func(ctx context.Context) {
		chargeAttempt(ctx, m, held, j.quote, entry)
	})
	finishRequestCost(detached, m.UserId, entry.RequestId, j.quote)
}

// RelayVideoHelper serves OpenAI /v1/videos: it relays the client's body and charges an
// accepted creation at the model's price per call or second. Other methods are relayed
// without a charge. Parameter c is the request context. Returns: a relay error, or nil.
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
	m := metalib.GetByContext(c)
	job, refusal := prepareVideo(c, m)
	if refusal != nil {
		return refusal
	}
	job.describe(c)
	if refusal := job.price(c); refusal != nil {
		return refusal
	}
	held, refusal := openReservation(c, m, job.quote, "video_preconsume", userVisibleModelName(m, job.request.Model))
	if refusal != nil {
		return refusal
	}
	defer billingAuditSafetyNet(c)
	accepted, uncertain := false, ""
	defer func() { job.settle(c, held, accepted, uncertain) }()

	body, refusal := job.mapBody(c)
	if refusal != nil {
		return refusal
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	resp, err := job.provider.DoRequest(c, m, bytes.NewBuffer(body))
	if err != nil {
		if c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) && !adaptor.RequestNotSent(c) {
			uncertain = "video_creation_connection_lost"
		}
		return openai.ErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}
	_, respErr := job.provider.DoResponse(c, resp, m) // video answers state no usage
	// An accepted job stays billable even if the client did not get the answer.
	accepted = respErr == nil || c.GetBool(adaptor.AsyncVideoAcceptedKey)
	if accepted {
		markBillingReconciled(c)
	} else if !ProviderRejectedVideoCreation(respErr) && !adaptor.ProviderReportedFailure(c) {
		uncertain = "video_creation_outcome_unknown"
	}
	return respErr
}
