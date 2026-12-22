package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

type commonAudioRequest struct {
	File *multipart.FileHeader `form:"file" binding:"required"`
}

// extractAudioModelFromMultipart reads the cached request body and binds the `model` form field.
// On any error or missing field, it returns an empty string and leaves the original body reusable.
func extractAudioModelFromMultipart(c *gin.Context) string {
	body, err := common.GetRequestBody(c)
	if err != nil || len(body) == 0 {
		return ""
	}
	// Restore body for binding
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	var req struct {
		Model string `form:"model"`
	}
	if err := c.ShouldBind(&req); err != nil {
		// Reset body and ignore error
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		return ""
	}
	// Reset body for downstream usage
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	return req.Model
}

func countAudioTokens(c *gin.Context, tokensPerSecond float64) (float64, error) {
	body, err := common.GetRequestBody(c)
	if err != nil {
		return 0, errors.WithStack(err)
	}

	reqBody := new(commonAudioRequest)
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	if err = c.ShouldBind(reqBody); err != nil {
		return 0, errors.WithStack(err)
	}

	reqFp, err := reqBody.File.Open()
	if err != nil {
		return 0, errors.WithStack(err)
	}
	defer reqFp.Close()

	return helper.GetAudioTokens(gmw.Ctx(c),
		reqFp,
		tokensPerSecond)
}

// RelayAudioHelper normalizes one standard audio request, meters its actual input
// unit and settles accepted work even if writing the result to the caller fails.
func RelayAudioHelper(c *gin.Context, relayMode int) *relaymodel.ErrorWithStatusCode {
	if relayMode == relaymode.AudioSpeech && isGeminiSpeechChannel(c.GetInt(ctxkey.Channel)) {
		return relayGeminiSpeech(c)
	}
	ctx := gmw.Ctx(c)
	meta := meta.GetByContext(c)
	audioModel := "whisper-1"

	tokenId := c.GetInt(ctxkey.TokenId)
	channelType := c.GetInt(ctxkey.Channel)
	channelId := c.GetInt(ctxkey.ChannelId)
	userId := c.GetInt(ctxkey.Id)
	// group := c.GetString(ctxkey.Group)
	tokenName := c.GetString(ctxkey.TokenName)

	var ttsRequest openai.TextToSpeechRequest
	if relayMode == relaymode.AudioSpeech {
		// Read JSON
		err := common.UnmarshalBodyReusable(c, &ttsRequest)
		// Check if JSON is valid
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_json", http.StatusBadRequest)
		}
		audioModel = ttsRequest.Model
		// Check if text is too long 4096
		if utf8.RuneCountInString(ttsRequest.Input) > 4096 {
			return openai.ErrorWrapper(errors.New("input is too long (over 4096 characters)"), "text_too_long", http.StatusBadRequest)
		}
	} else if relayMode == relaymode.AudioTranscription || relayMode == relaymode.AudioTranslation {
		// Extract `model` from multipart form for transcription/translation
		if m := extractAudioModelFromMultipart(c); m != "" {
			audioModel = m
		}
	}

	if strings.TrimSpace(audioModel) == "" {
		return openai.ErrorWrapper(errors.New("audio model must not be empty"), "invalid_audio_model", http.StatusBadRequest)
	}
	originalAudioModel := audioModel
	meta.OriginModelName = audioModel
	modelMapping := c.GetStringMapString(ctxkey.ModelMapping)
	if mapped := modelMapping[audioModel]; mapped != "" {
		audioModel = mapped
	}
	pricingModel := audioModel
	// Keep historical slugs usable without bypassing their administrator tariff.
	if channelType == channeltype.Mistral && audioModel == "voxtral-tts-2603" {
		audioModel = "voxtral-mini-tts-2603"
	}
	if channelType == channeltype.Mistral && audioModel == "voxtral-mini-transcribe-2602" {
		audioModel = "voxtral-mini-2602"
	}
	meta.ActualModelName = audioModel
	if (channelType == channeltype.Mistral || channelType == channeltype.Zhipu || channelType == channeltype.Zai) && relayMode == relaymode.AudioTranslation {
		return openai.ErrorWrapper(errors.New("this channel supports transcription, not a standard translation endpoint"), "unsupported_audio_translation", http.StatusBadRequest)
	}
	if channelType == channeltype.Groq && audioModel == "whisper-large-v3-turbo" && relayMode == relaymode.AudioTranslation {
		return openai.ErrorWrapper(errors.New("Whisper Large V3 Turbo supports transcription only"), "unsupported_audio_translation", http.StatusBadRequest)
	}
	if relayMode == relaymode.AudioSpeech && strings.TrimSpace(ttsRequest.Input) == "" {
		return openai.ErrorWrapper(errors.New("speech input must not be empty"), "invalid_audio_input", http.StatusBadRequest)
	}
	// The protocol is resolved per request, after mapping: only a Speech target
	// on a channel with an explicit azure_speech_endpoint uses Azure Speech.
	// Every other request, including a legacy deployment named like a Speech
	// target on a channel without that endpoint, keeps the existing path.
	isAzureSpeech := azure.RoutesToSpeech(channelType, meta.Config.AzureSpeechEndpoint, audioModel)
	if isAzureSpeech && relayMode != relaymode.AudioSpeech {
		return openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errors.Errorf("model %s uses Azure Speech, which serves only audio/speech", originalAudioModel)), "unsupported_audio_operation", http.StatusBadRequest)
	}
	var wireBody []byte
	var wireContentType, speechEndpoint string
	var speech *azure.SpeechRequest
	var err error
	if isAzureSpeech {
		var prepErr *relaymodel.ErrorWithStatusCode
		speech, speechEndpoint, prepErr = prepareAzureSpeech(c, meta.Config.AzureSpeechEndpoint, audioModel)
		if prepErr != nil {
			return prepErr
		}
		wireBody, wireContentType = speech.SSML, "application/ssml+xml"
	} else {
		wireBody, wireContentType, err = normalizeAudioWire(c, relayMode, channelType, audioModel, &ttsRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_audio_request", http.StatusBadRequest)
		}
	}

	// get channel-specific pricing if available
	var channelModelRatio, channelCompletionRatio map[string]float64
	var channelModelConfigs map[string]model.ModelConfigLocal
	if channelModel, ok := c.Get(ctxkey.ChannelModel); ok {
		if channel, ok := channelModel.(*model.Channel); ok {
			// Get from unified ModelConfigs only (after migration)
			channelModelRatio = channel.GetModelRatioFromConfigsWithContext(ctx)
			channelCompletionRatio = channel.GetCompletionRatioFromConfigsWithContext(ctx)
			channelModelConfigs = channel.GetModelPriceConfigsWithContext(ctx)
		}
	}

	// Use three-layer pricing system
	pricingAdaptor := resolvePricingAdaptor(meta)
	if isAzureSpeech {
		// Price the resolved protocol, not the channel: a Speech route uses only
		// its own explicit character tariff, never Azure OpenAI catalog rates.
		pricingAdaptor = &azure.SpeechAdaptor{}
	}
	modelRatio := pricing.ResolveModelRatioAt(pricingModel, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	billed := billedGroupFor(c, meta)
	groupRatio := billed.Ratio

	plan := newAudioPlan(relayMode, quotautil.ComputeInput{ModelName: pricingModel, ModelRatio: modelRatio, ChannelModelRatio: channelModelRatio,
		GroupRatio: billed.Group, ResidencyMultiplier: billed.Residency, ChannelModelConfigs: channelModelConfigs, ChannelCompletionRatio: channelCompletionRatio,
		PricingAdaptor: pricingAdaptor, RequestTime: meta.StartTime}, groupRatio)
	plan.azure = speech
	switch {
	case relayMode == relaymode.AudioTranscription || relayMode == relaymode.AudioTranslation:
		measured, err := countAudioTokens(c, 1)
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_audio_duration", http.StatusBadRequest)
		}
		plan.loadTranscription(c.Request, measured)
	case relayMode != relaymode.AudioSpeech:
		return openai.ErrorWrapper(errors.New("unexpected audio relay mode"), "unexpected_relay_mode", http.StatusBadRequest)
	case speech == nil:
		if err := plan.loadSpeech(wireBody); err != nil {
			return openai.ErrorWrapper(err, "invalid_audio_request", http.StatusBadRequest)
		}
	}
	quoted, err := plan.quote()
	if err != nil {
		if speech != nil {
			// A local tariff refusal: no provider call, no retry slot spent.
			return openai.ErrorWrapper(adaptor.RequestPricingNotConfigured(err), "azure_speech_tariff_required", http.StatusServiceUnavailable)
		}
		if adaptor.IsRequestPricingNotConfigured(err) {
			return openai.ErrorWrapper(err, "audio_pricing_not_configured", http.StatusServiceUnavailable)
		}
		return openai.ErrorWrapper(err, "invalid_audio_pricing", http.StatusBadRequest)
	}
	quota := quoted.quota
	preConsumedQuota, reserveErr := reservePaidRequestQuota(c, meta, quota, "audio_preconsume")
	if reserveErr != nil {
		return reserveErr
	}
	if preConsumedQuota > 0 {
		// Billing audit safety net
		markPreConsumed(c, preConsumedQuota)
		defer billingAuditSafetyNet(c)

		provisionalLogId := recordProvisionalLog(c, meta, originalAudioModel, preConsumedQuota)
		c.Set(ctxkey.ProvisionalLogId, provisionalLogId)
	}
	provLogID := c.GetInt(ctxkey.ProvisionalLogId)
	lg := gmw.GetLogger(c)
	// Until the provider answers 200 the attempt failed: retained tells whether it may
	// have worked anyway, and failure why.
	succeed, retained, failure := false, false, "audio_request_failed"
	defer func() {
		if succeed {
			return
		}
		owed := int64(0)
		if retained {
			owed = preConsumedQuota
		}
		failAudioAttempt(c, tokenId, preConsumedQuota, owed, failure)
	}()

	baseURL := channeltype.ChannelBaseURLs[channelType]
	requestURL := c.Request.URL.String()
	if c.GetString(ctxkey.BaseURL) != "" {
		baseURL = c.GetString(ctxkey.BaseURL)
	}

	fullRequestURL := openai.GetFullRequestURL(baseURL, requestURL, channelType)
	if speech != nil {
		fullRequestURL = speechEndpoint
	}
	if channelType == channeltype.Azure && !isAzureSpeech {
		apiVersion := meta.Config.APIVersion
		switch relayMode {
		case relaymode.AudioTranscription:
			// https://learn.microsoft.com/en-us/azure/ai-services/openai/whisper-quickstart?tabs=command-line#rest-api
			fullRequestURL = fmt.Sprintf("%s/openai/deployments/%s/audio/transcriptions?api-version=%s", baseURL, audioModel, apiVersion)
		case relaymode.AudioSpeech:
			// https://learn.microsoft.com/en-us/azure/ai-services/openai/text-to-speech-quickstart?tabs=command-line#rest-api
			fullRequestURL = fmt.Sprintf("%s/openai/deployments/%s/audio/speech?api-version=%s", baseURL, audioModel, apiVersion)
		}
	}
	if channelType == channeltype.Zhipu || channelType == channeltype.Zai {
		baseURL = strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/api/paas/v4")
		// Zhipu and Z.AI are the same platform under two brands and expose the same
		// OpenAI-compatible audio endpoints under /api/paas/v4. Z.AI serves only
		// transcription (GLM-ASR-2512); it publishes no text-to-speech model.
		// Sources: https://docs.bigmodel.cn/api-reference/模型-api/文本转语音
		// https://docs.bigmodel.cn/api-reference/模型-api/语音转文本
		// https://docs.z.ai/api-reference/audio/audio-transcriptions
		switch relayMode {
		case relaymode.AudioSpeech:
			fullRequestURL = fmt.Sprintf("%s/api/paas/v4/audio/speech", baseURL)
		case relaymode.AudioTranscription:
			fullRequestURL = fmt.Sprintf("%s/api/paas/v4/audio/transcriptions", baseURL)
		case relaymode.AudioTranslation:
			return openai.ErrorWrapper(
				errors.New("this provider does not offer an audio translation endpoint; GLM-ASR-2512 supports multilingual transcription via /v1/audio/transcriptions"),
				"unsupported_audio_translation", http.StatusBadRequest)
		}
	}

	// Dispatch only this attempt's normalized bytes. Keep the client body and
	// transport headers intact for another channel's mapping and audio metering.
	req, err := http.NewRequestWithContext(ctx, c.Request.Method, fullRequestURL, bytes.NewReader(wireBody))
	if err != nil {
		return openai.ErrorWrapper(adaptor.SanitizeRequestURLError(err), "new_request_failed", http.StatusInternalServerError)
	}

	if speech != nil {
		req.Header.Set("Ocp-Apim-Subscription-Key", strings.TrimPrefix(c.Request.Header.Get("Authorization"), "Bearer "))
		req.Header.Set("X-Microsoft-OutputFormat", speech.OutputFormat)
		req.Header.Set("User-Agent", "One API")
	} else if (relayMode == relaymode.AudioTranscription || relayMode == relaymode.AudioSpeech) && channelType == channeltype.Azure {
		// https://learn.microsoft.com/en-us/azure/ai-services/openai/whisper-quickstart?tabs=command-line#rest-api
		apiKey := c.Request.Header.Get("Authorization")
		apiKey = strings.TrimPrefix(apiKey, "Bearer ")
		req.Header.Set("api-key", apiKey)
	} else {
		req.Header.Set("Authorization", c.Request.Header.Get("Authorization"))
	}
	req.Header.Set("Content-Type", wireContentType)
	if speech == nil {
		req.Header.Set("Accept", c.Request.Header.Get("Accept"))
	}

	// Record what the caller actually asked for. The multipart body is excluded from
	// the generic request logger, so without this an upstream parameter rejection
	// leaves no gateway-side evidence of the request that caused it.
	logAudioRequestParameters(c, relayMode, audioModel, &ttsRequest)
	// Log upstream request for billing tracking
	lg.Info("sending audio request to upstream channel",
		zap.String("url", model.SanitizeLogUpstreamEndpoint(fullRequestURL)),
		zap.String("model", audioModel),
		zap.Int("relay_mode", relayMode))

	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)
	httpClient := client.HTTPClient
	if speech != nil {
		speechClient := *httpClient
		speechClient.CheckRedirect = rejectAzureSpeechRedirect
		httpClient = &speechClient
	}
	req, written := traceAudioWrite(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		transportErr, reached := audioTransportFailure(c, channelId, err, written())
		retained, failure = reached, "do_request_failed"
		if speech != nil {
			return azureSpeechTransportError(c, err, reached)
		}
		return transportErr
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			lg.Warn("close upstream audio response", zap.Error(err))
		}
	}()

	// Immediately record a provisional request cost using the estimated quota, even if we skipped physical pre-consume
	// (trusted path). This ensures cancellation cases are still tracked and later reconciled.
	{
		requestId := c.GetString(ctxkey.RequestId)
		if err := model.UpdateUserRequestCostQuotaByRequestID(userId, requestId, quota); err != nil {
			lg.Warn("record provisional user request cost failed", zap.Error(err))
		}
	}

	if resp.StatusCode != http.StatusOK {
		// Only an explicit client error proves that the provider refused the work.
		retained = resp.StatusCode < http.StatusBadRequest || resp.StatusCode >= http.StatusInternalServerError
		if speech != nil && resp.StatusCode < http.StatusBadRequest {
			retained = false // an unfollowed redirect is a definitive answer
		}
		failure = upstreamHTTPErrorReason
		recordUpstreamClientRejection(c, resp.StatusCode)
		if speech != nil {
			if resp.StatusCode >= 400 && resp.StatusCode <= 599 {
				return openai.UpstreamErrorWrapper(errors.New("Azure Speech rejected the synthesis request"), "azure_speech_upstream_error", resp.StatusCode)
			}
			return openai.ErrorWrapper(errors.New("unexpected Azure Speech response status"), "azure_speech_upstream_error", http.StatusBadGateway)
		}
		return RelayErrorHandler(resp)
	}
	responseErr := normalizeAudioResponse(resp, relayMode, channelType, ttsRequest.ResponseFormat)
	// A 200 is finished provider work, whether or not its body is usable: settle it
	// before returning a response validation or client-write error, and never replay
	// it. Azure Speech likewise bills a processed request that produced no audio.
	succeed = true
	c.Set(adaptor.AudioReceiptAcceptedKey, true)
	markBillingReconciled(c)
	meter := newAudioResponseMeter(plan, resp.Header.Get("Content-Type"), ttsRequest.ResponseFormat)

	// Capture trace ID from gin context now; the background context will not carry gin
	var traceID string
	if tid, err := gmw.TraceID(c); err == nil {
		traceID = tid.String()
	}

	defer func() {
		// Build a full log entry with IDs from gin.Context
		entry := &model.Log{
			UserId:      userId,
			UserUUID:    model.StringPtrIfNotEmpty(meta.UserUUID),
			ChannelId:   channelId,
			ChannelUUID: model.StringPtrIfNotEmpty(meta.ChannelUUID),
			// Token counts are the provider's; other units and estimates are in Content.
			ModelName:   originalAudioModel,
			TokenName:   tokenName,
			TokenUUID:   model.StringPtrIfNotEmpty(meta.TokenUUID),
			RequestId:   c.GetString(ctxkey.RequestId),
			TraceId:     traceID,
			ElapsedTime: helper.CalcElapsedTime(meta.StartTime), // capture request latency in ms
			Metadata:    billed.metadata(nil),
		}
		rejected := responseErr != nil && speech == nil
		goDetachedBillingWork(detachForBilling(c), "audioPostConsumeWithLog", func(bctx context.Context) {
			charge := settleAudioWork(bctx, plan, meter, rejected, preConsumedQuota, entry)
			entry.Content = billed.audit(fmt.Sprintf("audio input unit %s, model rate %.8g, group rate %.8g", charge.unit, modelRatio, billed.Group))
			billing.PostConsumeQuotaWithLog(bctx, tokenId, charge.quota-preConsumedQuota, charge.quota, entry, provLogID)
			// Replace the provisional cost with the final one.
			if err := model.UpdateUserRequestCostQuotaByRequestID(userId, entry.RequestId, charge.quota); err != nil {
				lg.Error("update user request cost failed", zap.Error(err))
			}
		})
	}()

	if responseErr != nil {
		// The body may still state what the provider counted. A read error leaves the
		// estimate, and the client gets the validation error either way.
		_, _ = io.Copy(meter, io.LimitReader(resp.Body, audioMeterMaxText))
		return openai.ErrorWrapper(responseErr, "invalid_audio_response", http.StatusBadGateway)
	}
	if speech != nil {
		if err := validateAzureSpeechResponseType(resp.Header.Get("Content-Type"), speech.MediaType); err != nil {
			return openai.ErrorWrapper(err, "invalid_audio_response", http.StatusBadGateway)
		}
		resp.Header.Set("Content-Type", speech.MediaType)
	}
	for k, v := range resp.Header {
		c.Writer.Header().Set(k, v[0])
	}
	c.Writer.WriteHeader(resp.StatusCode)

	if err := relayAudioBody(c.Writer, resp.Body, meter); err != nil {
		return openai.ErrorWrapper(err, "copy_response_body_failed", http.StatusInternalServerError)
	}
	return nil
}

// audioRollbackGateForTest, when non-nil, blocks the rollback goroutine spawned by
// goAudioRollbackPreConsumed until the channel is closed. audioRollbackObservedCtxErrForTest,
// when non-nil, records the context error observed by the rollback goroutine before it
// performs the refund DB write. Both are test seams to verify the rollback goroutine runs
// on a non-cancelled context after the request context is cancelled; they are always nil in
// production builds.
var audioRollbackGateForTest chan struct{}
var audioRollbackObservedCtxErrForTest func(error)

// goAudioRollbackPreConsumed refunds the pre-consumed quota of a failed audio request.
// It delegates to the shared goRollbackPreConsumed, which runs on a detached, c-free
// context (see that function for why). The test seams are snapshotted here on the
// request goroutine and passed by value.
func goAudioRollbackPreConsumed(c *gin.Context, tokenId int, preConsumedQuota int64) {
	goRollbackPreConsumed(c, "audioRollbackPreConsumed", tokenId, preConsumedQuota,
		audioRollbackGateForTest, audioRollbackObservedCtxErrForTest)
}

func getTextFromVTT(body []byte) (string, error) {
	return getTextFromSRT(body)
}

func getTextFromVerboseJSON(body []byte) (string, error) {
	var whisperResponse openai.WhisperVerboseJSONResponse
	if err := json.Unmarshal(body, &whisperResponse); err != nil {
		return "", errors.Wrap(err, "unmarshal_response_body_failed")
	}

	return whisperResponse.Text, nil
}

func getTextFromSRT(body []byte) (string, error) {
	var builder strings.Builder
	var textLine bool
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if textLine {
			builder.WriteString(line)
			textLine = false
			continue
		} else if strings.Contains(line, "-->") {
			textLine = true
			continue
		}
	}
	return builder.String(), nil
}

func getTextFromText(body []byte) (string, error) {
	return strings.TrimSuffix(string(body), "\n"), nil
}

func getTextFromJSON(body []byte) (string, error) {
	var whisperResponse openai.WhisperJSONResponse
	if err := json.Unmarshal(body, &whisperResponse); err != nil {
		return "", errors.Wrap(err, "unmarshal_response_body_failed")
	}
	return whisperResponse.Text, nil
}
