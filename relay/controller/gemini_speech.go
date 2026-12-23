package controller

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini/tts"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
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

// geminiSpeechJob is one speech request prepared for a Google channel.
type geminiSpeechJob struct {
	meta   *meta.Meta
	plan   *tts.Plan
	prices *geminiSpeechPrices
	target string
	req    *http.Request
	quote  int64
}

// prepareGeminiSpeech converts, prices and authorizes a speech request without any paid
// work. Parameters: ctx bounds the provider request, c is the request context and m the
// attempt. Returns: the job, or a refusal.
func prepareGeminiSpeech(ctx context.Context, c *gin.Context, m *meta.Meta) (*geminiSpeechJob, *relaymodel.ErrorWithStatusCode) {
	refuse := func(err error, code string, status int) (*geminiSpeechJob, *relaymodel.ErrorWithStatusCode) {
		return nil, openai.ErrorWrapper(err, code, status)
	}
	// The allowlist is built only from channel-owned configuration, before the body is
	// read, so no caller-controlled URL component can widen it.
	allowedTargets, err := geminiSpeechTargetPolicy(m)
	if err != nil {
		return refuse(err, "invalid_speech_channel", http.StatusBadRequest)
	}
	var request openai.TextToSpeechRequest
	if err := common.UnmarshalBodyReusable(c, &request); err != nil {
		return refuse(errors.New("invalid speech JSON"), "invalid_audio_request", http.StatusBadRequest)
	}
	m.OriginModelName = request.Model
	m.ActualModelName = meta.GetMappedModelName(request.Model, c.GetStringMapString(ctxkey.ModelMapping))
	m.Mode = relaymode.AudioSpeech
	body, _, err := normalizeAudioWire(c, relaymode.AudioSpeech, m.ChannelType, m.ActualModelName, &request)
	if err != nil {
		return refuse(err, "invalid_audio_request", http.StatusBadRequest)
	}
	provider := tts.GeminiAPI
	if m.ChannelType == channeltype.VertextAI {
		provider = tts.VertexAI
	}
	job := &geminiSpeechJob{meta: m}
	if job.plan, err = tts.Prepare(body, m.ActualModelName, provider); err != nil {
		return refuse(err, "invalid_audio_request", http.StatusBadRequest)
	}
	m.IsStream = job.plan.Stream
	if job.target, err = geminiSpeechURL(m, job.plan.UpstreamStream); err != nil {
		return refuse(err, "invalid_speech_channel", http.StatusBadRequest)
	}
	if !allowedTargets.MatchString(job.target) {
		return refuse(errors.New("speech destination is outside the selected channel policy"), "invalid_speech_channel", http.StatusBadRequest)
	}
	if job.req, err = http.NewRequestWithContext(ctx, http.MethodPost, job.target, bytes.NewReader(job.plan.Body)); err != nil {
		return refuse(errors.New("could not create speech request"), "invalid_speech_channel", http.StatusInternalServerError)
	}
	if job.prices, err = loadGeminiSpeechPrices(c, m); err != nil {
		return refuse(err, "invalid_audio_pricing", http.StatusBadRequest)
	}
	if job.quote, err = job.prices.reserve(job.plan.OutputLimit); err != nil {
		return refuse(err, "invalid_audio_pricing", http.StatusBadRequest)
	}
	switch {
	case m.ChannelType == channeltype.VertextAI:
		if err := (&vertexai.Adaptor{}).SetupRequestHeader(c, job.req, m); err != nil {
			return refuse(errors.New("could not authenticate Vertex speech channel"), "speech_auth_failed", http.StatusInternalServerError)
		}
	case m.APIKey == "":
		return refuse(errors.New("Gemini speech channel key is missing"), "speech_auth_failed", http.StatusInternalServerError)
	default:
		job.req.Header.Set("x-goog-api-key", m.APIKey)
	}
	job.req.Header.Set("Content-Type", "application/json")
	job.req.Header.Set("Accept", "application/json")
	if job.plan.UpstreamStream {
		job.req.Header.Set("Accept", "text/event-stream")
	}
	return job, nil
}

// relayGeminiSpeech serves one speech request on a Google channel. Every answer that
// Google bills is charged, even if it holds no audio or the client has left. Parameter c
// is the request context. Returns: a relay error, or nil.
func relayGeminiSpeech(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	ctx, cancel := context.WithCancel(gmw.Ctx(c))
	stopCancellation := context.AfterFunc(c.Request.Context(), cancel)
	defer func() { stopCancellation(); cancel() }()
	m := meta.GetByContext(c)
	job, refusal := prepareGeminiSpeech(ctx, c, m)
	if refusal != nil {
		return refusal
	}
	plan := job.plan
	held, refusal := openReservation(c, m, job.quote, "gemini_speech_preconsume", m.OriginModelName)
	if refusal != nil {
		return refusal
	}
	defer billingAuditSafetyNet(c)
	// Until Google answers 200 the attempt failed and costs owed. An answer costs what
	// its receipt says, and a panic while reading it leaves an unknown output.
	answered, owed, failure := false, int64(0), "audio_request_failed"
	receipt := tts.Receipt{PromptUnknown: true, OutputUnknown: true}
	defer func() {
		if answered {
			job.settle(c, receipt, held)
			return
		}
		failAudioAttempt(c, m.TokenId, held, owed, failure)
	}()
	lg := gmw.GetLogger(c)
	// Do not log the transcript, style, upstream response body, or voicekey_ credentials.
	lg.Debug("sending Gemini speech request", zap.String("model", m.ActualModelName), zap.String("format", plan.Format), zap.Bool("stream", plan.Stream))
	m.UpstreamRequestURL = job.target
	resp, reached, err := sendTracedRequest(c, job.req, refuseRedirect)
	if err != nil {
		failure = "do_request_failed"
		if reached && !geminiSpeechUnbilled(m, plan.UpstreamStream && ctx.Err() != nil) {
			owed = job.lostCharge(held)
		}
		return openai.ErrorWrapper(errors.Wrap(adaptor.SanitizeRequestURLError(err), "Gemini speech request failed"), "do_request_failed", http.StatusBadGateway)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			lg.Warn("close Gemini speech response", zap.Error(err))
		}
	}()
	recordRequestCost(c, job.quote)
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

// lostCharge estimates speech whose answer was lost after the request was sent. Parameter
// held is the reservation. Returns: the estimate, or held when it cannot be priced.
func (j *geminiSpeechJob) lostCharge(held int64) int64 {
	receipt, _ := completeGeminiSpeechReceipt(j.plan, j.meta.ActualModelName, tts.Receipt{PromptUnknown: true, OutputUnknown: true})
	charge, err := j.prices.charge(receipt)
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

// settle charges one answer with status 200. Parameters: c is the request context, receipt
// is what the answer proves and held the reservation. It returns nothing; the ledger writes
// outlive the request.
func (j *geminiSpeechJob) settle(c *gin.Context, receipt tts.Receipt, held int64) {
	lg, m := gmw.GetLogger(c), j.meta
	if geminiSpeechUnbilled(m, receipt.Unbilled) {
		failAudioAttempt(c, m.TokenId, held, 0, "unbilled_by_provider")
		return
	}
	// Paid work is never replayed, even if the client got no audio.
	c.Set(adaptor.AudioReceiptAcceptedKey, true)
	receipt, estimate := completeGeminiSpeechReceipt(j.plan, m.ActualModelName, receipt)
	total, err := j.prices.charge(receipt)
	if err != nil {
		lg.Error("price Gemini speech receipt failed; keeping the reservation", zap.Error(err))
		total, estimate = held, "audio_settlement_failed"
	}
	if estimate != "" {
		lg.Warn("Gemini speech usage is incomplete; recording an estimate", zap.String("reason", estimate), zap.Int("pcm_bytes", receipt.AudioBytes), zap.Int("prompt_tokens", receipt.PromptTokens), zap.Int("output_tokens", receipt.OutputTokens))
	}
	detached := detachForBilling(c)
	entry := newConsumeLog(detached, m, m.OriginModelName)
	entry.IsStream = m.IsStream
	entry.PromptTokens, entry.CompletionTokens, entry.CachedPromptTokens = receipt.PromptTokens, receipt.OutputTokens, receipt.CachedTokens
	entry.Metadata = billingEstimateMetadata(billedGroupFor(c, m).metadata(nil), estimate)
	entry.Content = fmt.Sprintf("Gemini speech token billing: cached_input=%d usage_complete=%t output_estimated_from_pcm=%t pcm_bytes=%d truncated=%t encoding_failed=%t",
		receipt.CachedTokens, receipt.UsageComplete, receipt.EstimatedOutput, receipt.AudioBytes, receipt.Truncated, receipt.EncodingFailed)
	goDetachedBillingWork(detached, "geminiSpeechPostConsume", func(ctx context.Context) {
		chargeAttempt(ctx, m, held, total, entry)
	})
	settleRequestCost(detached, m.UserId, entry.RequestId, total)
	markBillingReconciled(c)
}
