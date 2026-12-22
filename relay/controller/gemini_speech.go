package controller

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini/tts"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// isGeminiSpeechChannel selects native Google transports without affecting third-party bridges.
func isGeminiSpeechChannel(channel int) bool {
	return channel == channeltype.Gemini || channel == channeltype.GeminiOpenAICompatible || channel == channeltype.VertextAI
}

// geminiSpeechURL resolves a native endpoint while keeping administrator path prefixes intact.
func geminiSpeechURL(m *meta.Meta, streaming bool) (string, error) {
	modelID := tts.CanonicalModelID(m.ActualModelName)
	if modelID == "" {
		return "", errors.New("unsupported Gemini speech model")
	}
	override := m.UpstreamEndpointURLOverride()
	if override == "" && m.ChannelType == channeltype.VertextAI {
		if m.Config.VertexAIProjectID == "" {
			return "", errors.New("Vertex speech requires a project ID")
		}
		copy := *m
		copy.ActualModelName = modelID
		copy.IsStream = streaming
		copy.Mode = relaymode.AudioSpeech
		value, err := (&vertexai.Adaptor{}).GetRequestURL(&copy)
		if err != nil {
			return "", errors.Wrap(err, "resolve Vertex speech endpoint")
		}
		override = value
	}
	base := m.BaseURL
	if base == "" {
		base = channeltype.ChannelBaseURLs[m.ChannelType]
	}
	if override != "" {
		base = override
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.User != nil || parsed.Fragment != "" || parsed.Opaque != "" {
		return "", errors.New("invalid Gemini speech upstream URL")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return "", errors.New("invalid Gemini speech upstream query")
	}
	for key := range query {
		if key != "alt" {
			return "", errors.New("speech upstream credentials and options must not be placed in URL queries")
		}
	}
	if override == "" {
		path := strings.TrimSuffix(strings.TrimRight(parsed.Path, "/"), "/openai")
		version := "v1beta"
		for _, candidate := range []string{"v1beta", "v1alpha", "v1"} {
			if strings.HasSuffix(path, "/"+candidate) {
				version = candidate
				path = strings.TrimSuffix(path, "/"+candidate)
				break
			}
		}
		if m.Config.APIVersion != "" {
			version = m.Config.APIVersion
		}
		if version != "v1beta" && version != "v1alpha" && version != "v1" {
			return "", errors.New("invalid Gemini speech API version")
		}
		action := "generateContent"
		if streaming {
			action = "streamGenerateContent"
		}
		parsed.Path = path + "/" + version + "/models/" + modelID + ":" + action
		parsed.RawPath = ""
	}
	if streaming {
		query.Set("alt", "sse")
	} else {
		query.Del("alt")
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// relayGeminiSpeech converts and settles one speech attempt using the shared audio ledger.
// All validation precedes reservation; every answer that Google bills is charged, even
// if it holds no audio or the client has left.
func relayGeminiSpeech(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	ctx, cancel := context.WithCancel(gmw.Ctx(c))
	stopCancellation := context.AfterFunc(c.Request.Context(), cancel)
	defer func() { stopCancellation(); cancel() }()
	lg := gmw.GetLogger(c)
	m := meta.GetByContext(c)
	allowedTargets, err := geminiSpeechTargetPolicy(m)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_speech_channel", http.StatusBadRequest)
	}
	var request openai.TextToSpeechRequest
	if err := common.UnmarshalBodyReusable(c, &request); err != nil {
		return openai.ErrorWrapper(errors.New("invalid speech JSON"), "invalid_audio_request", http.StatusBadRequest)
	}
	m.OriginModelName = request.Model
	m.ActualModelName = meta.GetMappedModelName(request.Model, c.GetStringMapString(ctxkey.ModelMapping))
	m.Mode = relaymode.AudioSpeech
	body, _, err := normalizeAudioWire(c, relaymode.AudioSpeech, m.ChannelType, m.ActualModelName, &request)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_audio_request", http.StatusBadRequest)
	}
	provider := tts.GeminiAPI
	if m.ChannelType == channeltype.VertextAI {
		provider = tts.VertexAI
	}
	plan, err := tts.Prepare(body, m.ActualModelName, provider)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_audio_request", http.StatusBadRequest)
	}
	m.IsStream = plan.Stream
	target, err := geminiSpeechURL(m, plan.UpstreamStream)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_speech_channel", http.StatusBadRequest)
	}
	// The allowlist was built only from channel-owned configuration, before
	// reading this attempt's body. No caller-controlled URL component can widen it.
	if !allowedTargets.MatchString(target) {
		return openai.ErrorWrapper(errors.New("speech destination is outside the selected channel policy"), "invalid_speech_channel", http.StatusBadRequest)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(plan.Body))
	if err != nil {
		return openai.ErrorWrapper(errors.New("could not create speech request"), "invalid_speech_channel", http.StatusInternalServerError)
	}
	prices, err := loadGeminiSpeechPrices(c, m)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_audio_pricing", http.StatusBadRequest)
	}
	reservation, err := prices.reserve(plan.OutputLimit)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_audio_pricing", http.StatusBadRequest)
	}
	if m.ChannelType == channeltype.VertextAI {
		if err := (&vertexai.Adaptor{}).SetupRequestHeader(c, req, m); err != nil {
			return openai.ErrorWrapper(errors.New("could not authenticate Vertex speech channel"), "speech_auth_failed", http.StatusInternalServerError)
		}
	} else {
		if m.APIKey == "" {
			return openai.ErrorWrapper(errors.New("Gemini speech channel key is missing"), "speech_auth_failed", http.StatusInternalServerError)
		}
		req.Header.Set("x-goog-api-key", m.APIKey)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if plan.UpstreamStream {
		req.Header.Set("Accept", "text/event-stream")
	}
	userID, tokenID := c.GetInt(ctxkey.Id), c.GetInt(ctxkey.TokenId)
	prepaid, reserveErr := reservePaidRequestQuota(c, m, reservation, "gemini_speech_preconsume")
	if reserveErr != nil {
		return reserveErr
	}
	if prepaid > 0 {
		markPreConsumed(c, prepaid)
		defer billingAuditSafetyNet(c)
		c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(c, m, request.Model, prepaid))
	}
	// Until Google answers 200 the attempt failed and costs owed. An answer costs what
	// its receipt says, and a panic while reading it leaves an unknown output.
	answered, owed, failure := false, int64(0), "audio_request_failed"
	receipt := tts.Receipt{PromptUnknown: true, OutputUnknown: true}
	defer func() {
		if answered {
			settleGeminiSpeech(c, m, plan, prices, receipt, prepaid)
			return
		}
		failAudioAttempt(c, tokenID, prepaid, owed, failure)
	}()
	// Do not log the transcript, style, upstream response body, or voicekey_ credentials.
	lg.Debug("sending Gemini speech request", zap.String("model", m.ActualModelName), zap.String("format", plan.Format), zap.Bool("stream", plan.Stream))
	m.UpstreamRequestURL = target
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)
	// A redirect could leak a Google key to a different host. Do not follow it.
	httpClient := *client.HTTPClient
	httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	req, written := traceAudioWrite(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		failure = "do_request_failed"
		if !written() {
			c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
		} else if !geminiSpeechUnbilled(m, plan.UpstreamStream && ctx.Err() != nil) {
			owed = lostGeminiSpeechCharge(plan, m, prices, prepaid)
		}
		return openai.ErrorWrapper(errors.Wrap(adaptor.SanitizeRequestURLError(err), "Gemini speech request failed"), "do_request_failed", http.StatusBadGateway)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			lg.Warn("close Gemini speech response", zap.Error(err))
		}
	}()
	if err := model.UpdateUserRequestCostQuotaByRequestID(userID, c.GetString(ctxkey.RequestId), reservation); err != nil {
		lg.Warn("record provisional speech cost", zap.Error(err))
	}
	if resp.StatusCode != http.StatusOK {
		// Google bills no answer but a 200, server errors included, so the hold is
		// refunded. https://ai.google.dev/gemini-api/docs/billing#am-i-charged-for-failed-requests
		// https://cloud.google.com/vertex-ai/generative-ai/pricing
		failure = upstreamHTTPErrorReason
		recordUpstreamClientRejection(c, resp.StatusCode)
		status := resp.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		// Keep provider response bodies private, but preserve verified HTTP
		// provenance for the channel cooldown and error classifier.
		return openai.UpstreamErrorWrapper(errors.New("Gemini speech upstream rejected the request"), "gemini_speech_upstream_error", status)
	}
	answered = true
	receipt, err = plan.Forward(ctx, resp, c.Writer, func(accepted tts.Receipt) {
		receipt = accepted
		c.Set(adaptor.AudioReceiptAcceptedKey, true)
	})
	if err != nil {
		return openai.ErrorWrapper(err, "gemini_speech_response_failed", http.StatusBadGateway)
	}
	return nil
}

// geminiSpeechUnbilled reports whether an answer is free. Parameters: m is the
// attempt and unbilled tells that the Gemini API does not charge for it. Vertex AI
// publishes other rules: it charges the input of every filtered response with status
// 200 (https://cloud.google.com/vertex-ai/generative-ai/pricing) and does not say that
// a cancelled one is free.
func geminiSpeechUnbilled(m *meta.Meta, unbilled bool) bool {
	return unbilled && m.ChannelType != channeltype.VertextAI
}

// lostGeminiSpeechCharge estimates speech whose answer was lost after the request was
// sent. Parameters: plan and prices describe the request m, and held is its
// reservation. Returns: the estimate, or held when it cannot be priced.
func lostGeminiSpeechCharge(plan *tts.Plan, m *meta.Meta, prices *geminiSpeechPrices, held int64) int64 {
	receipt, _ := completeGeminiSpeechReceipt(plan, m.ActualModelName, tts.Receipt{PromptUnknown: true, OutputUnknown: true})
	charge, err := prices.charge(receipt)
	if err != nil {
		return held
	}
	return min(charge, held)
}

// completeGeminiSpeechReceipt estimates the counts that an answer left out, at the
// upper end. Parameters: plan is the request, modelName the provider model and receipt
// what the answer proves. Returns: the receipt to charge and the label of an estimated
// or incomplete count, empty when all counts are the provider's.
func completeGeminiSpeechReceipt(plan *tts.Plan, modelName string, receipt tts.Receipt) (tts.Receipt, string) {
	label := ""
	if !receipt.UsageComplete {
		label = audioUsageIncompleteReason
	}
	if receipt.PromptUnknown {
		receipt.PromptTokens, label = openai.CountTokenText(plan.Prompt, modelName), audioUsageMissingReason
	}
	if receipt.OutputUnknown {
		// The speed is applied by the gateway, so it does not change the provider's work.
		seconds := estimatedSpeechSeconds(plan.Prompt, 1)
		receipt.OutputTokens, label = min(audioTokensFor(seconds, tts.TokensPerSecond), plan.OutputLimit), audioUsageMissingReason
	}
	return receipt, label
}

// settleGeminiSpeech charges one answer with status 200. Parameters: c is the request
// context, m the attempt, plan and prices describe the request, receipt is what the
// answer proves and prepaid the reservation. The ledger writes are detached from the
// request and tracked by the server lifecycle.
func settleGeminiSpeech(c *gin.Context, m *meta.Meta, plan *tts.Plan, prices *geminiSpeechPrices, receipt tts.Receipt, prepaid int64) {
	lg := gmw.GetLogger(c)
	userID, tokenID, logID := c.GetInt(ctxkey.Id), c.GetInt(ctxkey.TokenId), c.GetInt(ctxkey.ProvisionalLogId)
	requestID := c.GetString(ctxkey.RequestId)
	if geminiSpeechUnbilled(m, receipt.Unbilled) {
		failAudioAttempt(c, tokenID, prepaid, 0, "unbilled_by_provider")
		return
	}
	// Paid work is never replayed, even if the client got no audio.
	c.Set(adaptor.AudioReceiptAcceptedKey, true)
	receipt, estimate := completeGeminiSpeechReceipt(plan, m.ActualModelName, receipt)
	total, err := prices.charge(receipt)
	if err != nil {
		lg.Error("price Gemini speech receipt failed; keeping the reservation", zap.Error(err))
		total, estimate = prepaid, "audio_settlement_failed"
	}
	var traceID string
	if id, err := gmw.TraceID(c); err == nil {
		traceID = id.String()
	}
	entry := &model.Log{
		UserId: userID, UserUUID: model.StringPtrIfNotEmpty(m.UserUUID),
		ChannelId: m.ChannelId, ChannelUUID: model.StringPtrIfNotEmpty(m.ChannelUUID),
		TokenName: c.GetString(ctxkey.TokenName), TokenUUID: model.StringPtrIfNotEmpty(m.TokenUUID),
		PromptTokens: receipt.PromptTokens, CompletionTokens: receipt.OutputTokens,
		CachedPromptTokens: receipt.CachedTokens, IsStream: m.IsStream,
		ModelName: m.OriginModelName, RequestId: requestID, TraceId: traceID,
		ElapsedTime: helper.CalcElapsedTime(m.StartTime),
		Metadata:    billingEstimateMetadata(billedGroupFor(c, m).metadata(nil), estimate),
		Content:     fmt.Sprintf("Gemini speech token billing: cached_input=%d usage_complete=%t output_estimated_from_pcm=%t pcm_bytes=%d truncated=%t encoding_failed=%t", receipt.CachedTokens, receipt.UsageComplete, receipt.EstimatedOutput, receipt.AudioBytes, receipt.Truncated, receipt.EncodingFailed),
	}
	if estimate != "" {
		lg.Warn("Gemini speech usage is incomplete; recording an estimate", zap.String("reason", estimate), zap.Int("pcm_bytes", receipt.AudioBytes), zap.Int("prompt_tokens", receipt.PromptTokens), zap.Int("output_tokens", receipt.OutputTokens))
	}
	bg := detachForBilling(c)
	graceful.GoCritical(bg, "geminiSpeechPostConsume", func(ctx context.Context) {
		// Create the timeout inside the task; cancelling it on request return would abort settlement.
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		billing.PostConsumeQuotaWithLog(ctx, tokenID, total-prepaid, total, entry, logID)
	})
	if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, total); err != nil {
		lg.Error("update Gemini speech request cost", zap.Error(err))
	}
	markBillingReconciled(c)
}
