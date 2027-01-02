package controller

import (
	"bytes"
	"cmp"
	"context"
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
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/adaptor/cohere"
	"github.com/Laisky/one-api/relay/adaptor/deepinfra"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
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

// audioJob is one audio request of the OpenAI protocol, prepared for its channel.
type audioJob struct {
	mode int
	meta *meta.Meta
	// request is the decoded speech request, zero for an upload.
	request openai.TextToSpeechRequest
	// pricedModel is the mapped model as the administrator prices it.
	pricedModel string

	// speech and speechEndpoint are set for a request that Azure Speech serves.
	speech         *azure.SpeechRequest
	speechEndpoint string
	body           []byte
	contentType    string

	plan   audioPlan
	billed billedGroup
	quote  int64
}

// resolveModel decodes the client's model and speech text and maps the model for the
// channel. Parameter c is the request context. Returns: a refusal of a request that the
// channel cannot serve, or nil.
func (j *audioJob) resolveModel(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	name := "whisper-1"
	if j.mode == relaymode.AudioSpeech {
		if err := common.UnmarshalBodyReusable(c, &j.request); err != nil {
			return openai.ErrorWrapper(err, "invalid_json", http.StatusBadRequest)
		}
		if utf8.RuneCountInString(j.request.Input) > 4096 {
			return openai.ErrorWrapper(errors.New("input is too long (over 4096 characters)"), "text_too_long", http.StatusBadRequest)
		}
		name = j.request.Model
	} else {
		name = cmp.Or(extractAudioModelFromMultipart(c), name)
	}
	if strings.TrimSpace(name) == "" {
		return openai.ErrorWrapper(errors.New("audio model must not be empty"), "invalid_audio_model", http.StatusBadRequest)
	}
	j.meta.OriginModelName = name
	j.pricedModel = cmp.Or(c.GetStringMapString(ctxkey.ModelMapping)[name], name)
	name = j.pricedModel
	channel := j.meta.ChannelType
	if channel == channeltype.Mistral {
		// Keep historical slugs usable without bypassing their administrator tariff.
		switch name {
		case "voxtral-tts-2603":
			name = "voxtral-mini-tts-2603"
		case "voxtral-mini-transcribe-2602":
			name = "voxtral-mini-2602"
		}
	}
	j.meta.ActualModelName = name

	switch {
	case channel == channeltype.DeepInfra && deepinfra.RequiresOfflineTranscription(name) && j.mode != relaymode.AudioTranscription:
		return openai.ErrorWrapper(errors.New("this DeepInfra model requires the offline transcription API"), "unsupported_audio_operation", http.StatusBadRequest)
	case channel == channeltype.Cohere && j.mode != relaymode.AudioTranscription:
		return openai.ErrorWrapper(errors.New("Cohere supports the native audio transcription endpoint only"), "unsupported_audio_operation", http.StatusBadRequest)
	case j.mode == relaymode.AudioTranslation && (channel == channeltype.Mistral || channel == channeltype.Zhipu || channel == channeltype.Zai):
		return openai.ErrorWrapper(errors.New("this channel supports transcription, not a standard translation endpoint"), "unsupported_audio_translation", http.StatusBadRequest)
	case j.mode == relaymode.AudioTranslation && channel == channeltype.Groq && name == "whisper-large-v3-turbo":
		return openai.ErrorWrapper(errors.New("Whisper Large V3 Turbo supports transcription only"), "unsupported_audio_translation", http.StatusBadRequest)
	case j.mode == relaymode.AudioSpeech && strings.TrimSpace(j.request.Input) == "":
		return openai.ErrorWrapper(errors.New("speech input must not be empty"), "invalid_audio_input", http.StatusBadRequest)
	}
	return nil
}

// buildBody builds the body for the provider and leaves the client's own for a retry on
// another channel. The protocol follows the mapped model: only a Speech target on a
// channel with an explicit azure_speech_endpoint uses Azure Speech. Parameter c is the
// request context. Returns: a refusal, or nil.
func (j *audioJob) buildBody(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	m := j.meta
	if !azure.RoutesToSpeech(m.ChannelType, m.Config.AzureSpeechEndpoint, m.ActualModelName) {
		var err error
		if j.body, j.contentType, err = normalizeAudioWire(c, j.mode, m.ChannelType, m.ActualModelName, &j.request); err != nil {
			return openai.ErrorWrapper(err, "invalid_audio_request", http.StatusBadRequest)
		}
		return nil
	}
	if j.mode != relaymode.AudioSpeech {
		return openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errors.Errorf("model %s uses Azure Speech, which serves only audio/speech", m.OriginModelName)), "unsupported_audio_operation", http.StatusBadRequest)
	}
	speech, endpoint, refusal := prepareAzureSpeech(c, m.Config.AzureSpeechEndpoint, m.ActualModelName)
	if refusal != nil {
		return refusal
	}
	j.speech, j.speechEndpoint = speech, endpoint
	j.body, j.contentType = speech.SSML, "application/ssml+xml"
	return nil
}

// price resolves the tariff, measures the input and quotes the request. Parameter c is
// the request context. Returns: a refusal of a request without a usable price, or nil.
func (j *audioJob) price(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	prices, billed := priceSources(c, j.meta, j.pricedModel)
	if j.speech != nil {
		// Price the resolved protocol, not the channel: a Speech route uses only
		// its own explicit character tariff, never Azure OpenAI catalog rates.
		prices.PricingAdaptor = &azure.SpeechAdaptor{}
		prices.ModelRatio = pricing.ResolveModelRatioAt(j.pricedModel, prices.ChannelModelConfigs, prices.ChannelModelRatio, prices.PricingAdaptor, prices.RequestTime)
	}
	j.billed, j.plan = billed, newAudioPlan(j.mode, prices, billed.Ratio)
	j.plan.azure = j.speech
	if j.mode != relaymode.AudioSpeech {
		measured, err := countAudioTokens(c, 1)
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_audio_duration", http.StatusBadRequest)
		}
		j.plan.loadTranscription(c.Request, measured)
	} else if j.speech == nil {
		if err := j.plan.loadSpeech(j.body); err != nil {
			return openai.ErrorWrapper(err, "invalid_audio_request", http.StatusBadRequest)
		}
	}
	quoted, err := j.plan.quote()
	switch {
	case err == nil:
		j.quote = quoted.quota
		return nil
	case j.speech != nil:
		// A local tariff refusal: no provider call, no retry slot spent.
		return openai.ErrorWrapper(adaptor.RequestPricingNotConfigured(err), "azure_speech_tariff_required", http.StatusServiceUnavailable)
	case adaptor.IsRequestPricingNotConfigured(err):
		return openai.ErrorWrapper(err, "audio_pricing_not_configured", http.StatusServiceUnavailable)
	default:
		return openai.ErrorWrapper(err, "invalid_audio_pricing", http.StatusBadRequest)
	}
}

// newRequest builds the provider request with the channel's URL and credential. Parameter
// c is the request context, whose headers hold the credential. Returns: the request, or an
// error for an invalid URL.
func (j *audioJob) newRequest(c *gin.Context) (*http.Request, error) {
	m := j.meta
	base := cmp.Or(c.GetString(ctxkey.BaseURL), channeltype.ChannelBaseURLs[m.ChannelType])
	operation := "transcriptions"
	if j.mode == relaymode.AudioSpeech {
		operation = "speech"
	}
	azureOpenAI := j.speech == nil && m.ChannelType == channeltype.Azure && j.mode != relaymode.AudioTranslation
	var target string
	switch {
	case j.speech != nil:
		target = j.speechEndpoint
	case azureOpenAI:
		// https://learn.microsoft.com/en-us/azure/ai-services/openai/whisper-quickstart?tabs=command-line#rest-api
		// https://learn.microsoft.com/en-us/azure/ai-services/openai/text-to-speech-quickstart?tabs=command-line#rest-api
		target = fmt.Sprintf("%s/openai/deployments/%s/audio/%s?api-version=%s", base, m.ActualModelName, operation, m.Config.APIVersion)
	case m.ChannelType == channeltype.DeepInfra && deepinfra.RequiresOfflineTranscription(m.ActualModelName):
		target = deepinfra.OfflineTranscriptionURL(base)
	case m.ChannelType == channeltype.Cohere:
		target = cohere.TranscriptionURL(base, m.UpstreamEndpointURLOverride())
	case m.ChannelType == channeltype.Zhipu || m.ChannelType == channeltype.Zai:
		// The two brands of one platform serve the same endpoints; Z.AI has no speech model.
		// https://docs.bigmodel.cn/api-reference/模型-api/文本转语音
		// https://docs.bigmodel.cn/api-reference/模型-api/语音转文本
		// https://docs.z.ai/api-reference/audio/audio-transcriptions
		target = strings.TrimSuffix(strings.TrimRight(base, "/"), "/api/paas/v4") + "/api/paas/v4/audio/" + operation
	default:
		target = openai.GetFullRequestURL(base, c.Request.URL.String(), m.ChannelType)
	}
	req, err := http.NewRequestWithContext(gmw.Ctx(c), c.Request.Method, target, bytes.NewReader(j.body))
	if err != nil {
		return nil, adaptor.SanitizeRequestURLError(err)
	}
	authorization := c.Request.Header.Get("Authorization")
	apiKey := strings.TrimPrefix(authorization, "Bearer ")
	switch {
	case j.speech != nil:
		req.Header.Set("Ocp-Apim-Subscription-Key", apiKey)
		req.Header.Set("X-Microsoft-OutputFormat", j.speech.OutputFormat)
		req.Header.Set("User-Agent", "One API")
	case azureOpenAI:
		req.Header.Set("api-key", apiKey)
	default:
		req.Header.Set("Authorization", authorization)
	}
	req.Header.Set("Content-Type", j.contentType)
	if j.speech == nil {
		req.Header.Set("Accept", c.Request.Header.Get("Accept"))
	}
	return req, nil
}

// RelayAudioHelper serves one speech, transcription or translation request. It meters the
// real input unit and charges accepted work even if the answer does not reach the client.
// Parameters: c is the request context and relayMode the audio operation. Returns: a relay
// error, or nil.
func RelayAudioHelper(c *gin.Context, relayMode int) *relaymodel.ErrorWithStatusCode {
	if relayMode == relaymode.AudioSpeech && isGeminiSpeechChannel(c.GetInt(ctxkey.Channel)) {
		return relayGeminiSpeech(c)
	}
	m := meta.GetByContext(c)
	job := &audioJob{mode: relayMode, meta: m}
	for _, prepare := range []func(*gin.Context) *relaymodel.ErrorWithStatusCode{job.resolveModel, job.buildBody, job.price} {
		if refusal := prepare(c); refusal != nil {
			return refusal
		}
	}
	held, refusal := openReservation(c, m, job.quote, "audio_preconsume", m.OriginModelName)
	if refusal != nil {
		return refusal
	}
	defer billingAuditSafetyNet(c)
	// Until the provider answers 200 the attempt failed: owed is what it may have earned
	// anyway, and failure says why.
	succeeded, owed, failure := false, int64(0), "audio_request_failed"
	defer func() {
		if !succeeded {
			failAudioAttempt(c, m.TokenId, held, owed, failure)
		}
	}()

	req, err := job.newRequest(c)
	if err != nil {
		return openai.ErrorWrapper(err, "new_request_failed", http.StatusInternalServerError)
	}
	lg := gmw.GetLogger(c)
	logAudioRequestParameters(c, relayMode, m.ActualModelName, &job.request)
	lg.Info("sending audio request to upstream channel",
		zap.String("url", model.SanitizeLogUpstreamEndpoint(req.URL.String())),
		zap.String("model", m.ActualModelName),
		zap.Int("relay_mode", relayMode))

	var redirect func(*http.Request, []*http.Request) error
	if job.speech != nil {
		redirect = refuseRedirect
	}
	resp, reached, err := sendTracedRequest(c, req, redirect)
	if err != nil {
		failure = "do_request_failed"
		if reached {
			owed = held
		}
		if job.speech != nil {
			return azureSpeechTransportError(c, err, reached)
		}
		return openai.ErrorWrapper(errors.Wrapf(adaptor.SanitizeRequestURLError(err), "upstream audio request failed for channel %d", m.ChannelId),
			"do_request_failed", http.StatusInternalServerError)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			lg.Warn("close upstream audio response", zap.Error(err))
		}
	}()
	recordRequestCost(c, job.quote)

	if resp.StatusCode != http.StatusOK {
		failure = upstreamHTTPErrorReason
		recordUpstreamClientRejection(c, resp.StatusCode)
		// Only a refusal before any work is free. An unfollowed redirect is one too.
		if !c.GetBool(upstreamClientRejectionKey) && (job.speech == nil || resp.StatusCode >= http.StatusBadRequest) {
			owed = held
		}
		if job.speech != nil {
			return azureSpeechStatusError(resp.StatusCode)
		}
		return RelayErrorHandler(resp)
	}
	responseErr := normalizeAudioResponse(resp, relayMode, m.ChannelType, job.request.ResponseFormat)
	succeeded = true
	return job.deliver(c, resp, responseErr, held)
}

// deliver relays an answer with status 200 and charges it. That answer is finished
// provider work, whether or not its body is usable, so it is settled even after an error
// and never replayed; Azure Speech likewise bills a request that produced no audio.
// Parameters: c is the attempt's context, resp the answer, responseErr says why its body is
// unusable, and held is the reservation. Returns: a relay error, or nil.
func (j *audioJob) deliver(c *gin.Context, resp *http.Response, responseErr error, held int64) *relaymodel.ErrorWithStatusCode {
	c.Set(adaptor.AudioReceiptAcceptedKey, true)
	markBillingReconciled(c)
	meter := newAudioResponseMeter(j.plan, resp.Header.Get("Content-Type"), j.request.ResponseFormat)
	defer func() {
		detached := detachForBilling(c)
		// Token counts are the provider's; other units and estimates are in Content.
		entry := newConsumeLog(detached, j.meta, j.meta.OriginModelName)
		entry.Metadata = j.billed.metadata(nil)
		goDetachedBillingWork(detached, "audioPostConsumeWithLog", func(ctx context.Context) {
			charge := settleAudioWork(ctx, j.plan, meter, responseErr != nil && j.speech == nil, held, entry)
			entry.Content = j.billed.audit(fmt.Sprintf("audio input unit %s, model rate %.8g, group rate %.8g", charge.unit, j.plan.tokens.ModelRatio, j.billed.Group))
			chargeAttempt(ctx, j.meta, held, charge.quota, entry)
			settleRequestCost(ctx, j.meta.UserId, entry.RequestId, charge.quota)
		})
	}()

	if responseErr != nil {
		// The body may still state what the provider counted. A read error leaves the
		// estimate, and the client gets the validation error either way.
		_, _ = io.Copy(meter, io.LimitReader(resp.Body, audioMeterMaxText))
		return openai.ErrorWrapper(responseErr, "invalid_audio_response", http.StatusBadGateway)
	}
	if j.speech != nil {
		if err := validateAzureSpeechResponseType(resp.Header.Get("Content-Type"), j.speech.MediaType); err != nil {
			return openai.ErrorWrapper(err, "invalid_audio_response", http.StatusBadGateway)
		}
		resp.Header.Set("Content-Type", j.speech.MediaType)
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
