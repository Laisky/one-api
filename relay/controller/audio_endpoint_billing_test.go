package controller

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// audioCall is one request to an audio endpoint answered by a scripted provider.
type audioCall struct {
	// channel is the channel type, OpenAI when zero.
	channel int
	model   string
	// speech is the JSON body of a speech request without its model; empty uploads
	// a silent recording of two seconds with the fields of form.
	speech string
	form   map[string]string
	answer http.HandlerFunc
	config *model.ModelConfigLocal
	// balance overrides the default owner balance.
	balance int64
	writer  func(gin.ResponseWriter) gin.ResponseWriter
}

// audioCallOutcome is what one call cost after the relay gave up or succeeded.
type audioCallOutcome struct {
	held, charged int64
	calls         int
	body          string
	log           model.Log
	logs          int
	err           *relaymodel.ErrorWithStatusCode
	c             *gin.Context
}

// answer returns a handler that sends one complete response. Parameters: status and
// contentType describe it and body is its payload.
func audioAnswer(status int, contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// relay sends the call through the production helper and then ends the request like
// the relay loop does when no other channel can serve it. Parameter t is the test.
// Returns: the reservation, the final charge and its consume logs.
func (a audioCall) relay(t *testing.T) audioCallOutcome {
	t.Helper()
	balance := a.balance
	if balance == 0 {
		balance = 10_000_000
	}
	xaiVideoSetup(t, balance, false)
	outcome := audioCallOutcome{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outcome.calls++
		_, _ = io.Copy(io.Discard, r.Body)
		a.answer(w, r)
	}))
	t.Cleanup(server.Close)
	previous := client.HTTPClient
	client.HTTPClient = server.Client()
	t.Cleanup(func() { client.HTTPClient = previous })

	path, mode, contentType := "/v1/audio/speech", relaymode.AudioSpeech, "application/json"
	body := `{"model":"alias","voice":"alloy",` + a.speech + `}`
	if a.speech == "" {
		path, mode = "/v1/audio/transcriptions", relaymode.AudioTranscription
		var form bytes.Buffer
		writer := multipart.NewWriter(&form)
		require.NoError(t, writer.WriteField("model", "alias"))
		for name, value := range a.form {
			require.NoError(t, writer.WriteField(name, value))
		}
		file, err := writer.CreateFormFile("file", "speech.wav")
		require.NoError(t, err)
		_, err = file.Write(silentWAV(t, 2))
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		body, contentType = form.String(), writer.FormDataContentType()
	}
	channel := a.channel
	if channel == 0 {
		channel = channeltype.OpenAI
	}
	c, w, id := protocolContext(t, channel, a.model, path, body, server.URL, balance, 1, false, a.config)
	if channel == channeltype.Azure {
		c.Set(ctxkey.Config, model.ChannelConfig{APIVersion: "2025-04-01-preview"})
	}
	c.Request.Header.Set("Content-Type", contentType)
	c.Set(ctxkey.ContentType, contentType)
	if a.writer != nil {
		c.Writer = a.writer(c.Writer)
	}
	clearNativeSettledLedger(t, id)
	outcome.c = c
	outcome.err = RelayAudioHelper(c, mode)
	drainCriticalTasks(t)
	outcome.held = c.GetInt64(ctxkey.PreConsumedQuotaAmount)
	if outcome.err != nil {
		SettleTerminalRetainedReservation(c)
		drainCriticalTasks(t)
	}
	outcome.charged, outcome.body = balance-reloadUserQuota(t), w.Body.String()
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ? AND quota > 0", id, model.LogTypeConsume).Find(&logs).Error)
	outcome.logs = len(logs)
	if len(logs) > 0 {
		outcome.log = logs[0]
		require.EqualValues(t, outcome.charged, logs[0].Quota)
	}
	if outcome.calls > 0 {
		require.Equal(t, outcome.charged, requestCostQuota(t, id))
	}
	return outcome
}

// requireAudioLabel checks whether a consume log calls its charge an estimate.
// Parameters: t is the test, log the entry and reason the expected label, empty for
// a charge that the provider's counts confirm.
func requireAudioLabel(t *testing.T, log model.Log, reason string) {
	t.Helper()
	if reason == "" {
		require.NotContains(t, log.Metadata, "billing_estimated")
		return
	}
	require.Equal(t, true, log.Metadata["billing_estimated"])
	require.Equal(t, reason, log.Metadata["billing_estimate_reason"])
}

// TestSpeechSettlesProviderTokens proves that gpt-4o-mini-tts pays its text input at
// $0.60 and its generated audio at $12.00 per 1M tokens, 0.3 and 6 quota
// (https://developers.openai.com/api/docs/pricing), from the usage of
// speech.audio.done, and from the length of the audio when the response is binary.
func TestSpeechSettlesProviderTokens(t *testing.T) {
	const input = `"input":"Hello, this is a test."` // 2.4 quota of text tokens
	done := func(usage string) string {
		return `data: {"type":"speech.audio.delta","audio":"AAAA"}` + "\n\n" + `data: {"type":"speech.audio.done"` + usage + "}\n\n"
	}
	tenSeconds := strings.Repeat("\x00", 10*24000*2)
	for _, tc := range []struct {
		name, request, contentType, response string
		want                                 int64
		prompt, completion                   int
		estimate                             string
	}{
		{"usage of the event stream", input + `,"stream_format":"sse"`, "text/event-stream",
			done(`,"usage":{"input_tokens":14,"output_tokens":101,"total_tokens":115}`), 611, 14, 101, ""},
		// The stream is complete, so its three bytes are all the audio there is.
		{"event stream without usage", input + `,"stream_format":"sse","response_format":"pcm"`, "text/event-stream",
			done(""), 9, 0, 0, "audio_usage_not_reported"},
		{"usage without output tokens", input + `,"stream_format":"sse"`, "text/event-stream",
			done(`,"usage":{"input_tokens":14}`), 281, 14, 0, "audio_usage_incomplete"},
		// 1,250 tokens per minute: ten seconds are 209 tokens.
		{"binary wav", input + `,"response_format":"wav"`, "audio/wav", string(silentWAV(t, 10)), 3 + 209*6, 0, 0, "audio_usage_not_reported"},
		{"binary pcm", input + `,"response_format":"pcm"`, "audio/pcm", tenSeconds, 3 + 209*6, 0, 0, "audio_usage_not_reported"},
		// 22 characters of slow speech last 2.2 seconds, or 46 tokens.
		{"binary of unknown length", input, "audio/mpeg", "not audio", 3 + 46*6, 0, 0, "audio_usage_not_reported"},
		{"instructions are input tokens", input + `,"response_format":"pcm","instructions":"Speak in a cheerful tone."`, "audio/pcm", tenSeconds, 6 + 209*6, 0, 0, "audio_usage_not_reported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := audioCall{model: "gpt-4o-mini-tts", speech: tc.request, answer: audioAnswer(200, tc.contentType, tc.response)}.relay(t)
			require.Nil(t, got.err)
			require.Equal(t, tc.want, got.charged)
			require.Equal(t, 1, got.logs, "one consume log per charge")
			require.Equal(t, tc.prompt, got.log.PromptTokens, "only the provider's counts are logged")
			require.Equal(t, tc.completion, got.log.CompletionTokens)
			require.Equal(t, tc.response, got.body, "the client receives the provider's bytes")
			requireAudioLabel(t, got.log, tc.estimate)
		})
	}
}

// TestSpeechReservationCoversTypicalSpeech proves that a caller must be able to fund
// the audio of the given text, not only its characters at the text price.
func TestSpeechReservationCoversTypicalSpeech(t *testing.T) {
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 20) // 900 characters, about a minute
	wav := string(silentWAV(t, 60))
	got := audioCall{model: "gpt-4o-mini-tts", speech: `"input":"` + text + `","response_format":"wav"`, answer: audioAnswer(200, "audio/wav", wav)}.relay(t)
	require.Nil(t, got.err)
	require.Greater(t, got.charged, int64(1250*6))
	require.GreaterOrEqual(t, got.held, got.charged)

	got = audioCall{model: "gpt-4o-mini-tts", speech: `"input":"` + text + `"`, balance: 3000, answer: audioAnswer(200, "audio/wav", wav)}.relay(t)
	require.NotNil(t, got.err)
	require.Equal(t, http.StatusForbidden, got.err.StatusCode)
	require.Zero(t, got.calls, "an unfunded request never reaches the provider")
	require.Zero(t, got.charged)
}

// TestTranscriptionSettlesProviderTokens proves that gpt-4o-transcribe pays text
// input, audio input and text output at $2.50, $6.00 and $10.00 per 1M tokens (1.25,
// 3 and 5 quota), and its mini version half of that, from every response shape
// (https://developers.openai.com/api/docs/pricing). whisper-1 keeps its $0.006 per
// minute, 50 quota per billed second.
func TestTranscriptionSettlesProviderTokens(t *testing.T) {
	const tokens = `{"type":"tokens","input_tokens":14,"input_token_details":{"text_tokens":4,"audio_tokens":10},"output_tokens":45,"total_tokens":59}`
	for _, tc := range []struct {
		name, model, contentType, response string
		form                               map[string]string
		want                               int64
		prompt, completion                 int
		estimate                           string
	}{
		{"json", "gpt-4o-transcribe", "application/json", `{"text":"hello","usage":` + tokens + `}`, nil, 5 + 30 + 225, 14, 45, ""},
		{"json of the mini model", "gpt-4o-mini-transcribe", "application/json", `{"text":"hello","usage":` + tokens + `}`, nil, 130, 14, 45, ""},
		{"event stream", "gpt-4o-transcribe", "text/event-stream",
			`data: {"type":"transcript.text.delta","delta":"hel"}` + "\n\n" + `data: {"type":"transcript.text.done","text":"hello","usage":` + tokens + "}\n\n",
			map[string]string{"stream": "true"}, 260, 14, 45, ""},
		{"input without a modality", "gpt-4o-transcribe", "application/json", `{"text":"hello","usage":{"type":"tokens","input_tokens":14,"output_tokens":45,"total_tokens":59}}`,
			nil, 14*3 + 225, 14, 45, "unattributed_tokens_at_audio_price"},
		{"silence has no output", "gpt-4o-transcribe", "application/json", `{"text":"","usage":{"type":"tokens","input_tokens":20,"input_token_details":{"text_tokens":0,"audio_tokens":20},"output_tokens":0,"total_tokens":20}}`,
			nil, 60, 20, 0, ""},
		// 27 reported seconds: 270 audio tokens and 108 text tokens at 4 per second.
		{"diarized duration", "gpt-4o-transcribe-diarize", "application/json", `{"task":"transcribe","duration":27.4,"text":"hello","segments":[],"usage":{"type":"duration","seconds":27}}`,
			map[string]string{"response_format": "diarized_json"}, 810 + 540, 0, 0, "audio_usage_not_reported"},
		{"text format", "gpt-4o-transcribe", "text/plain", "hello\n", map[string]string{"response_format": "text"}, 20*3 + 8*5, 0, 0, "audio_usage_not_reported"},
		{"text format with a prompt and a speaker sample", "gpt-4o-transcribe", "text/plain", "hello\n",
			map[string]string{"response_format": "text", "prompt": "hello", "known_speaker_references[]": "data:audio/wav;base64,AAAA"}, 2 + 120*3 + 8*5, 0, 0, "audio_usage_not_reported"},
		{"whisper duration", "whisper-1", "application/json", `{"task":"transcribe","duration":3.32,"text":"hello","usage":{"type":"duration","seconds":4}}`,
			map[string]string{"response_format": "verbose_json"}, 200, 0, 0, ""},
		{"whisper subtitles", "whisper-1", "text/plain", "1\n00:00:00,000 --> 00:00:02,000\nhello\n", map[string]string{"response_format": "srt"}, 100, 0, 0, ""},
		// Per-minute models keep their unit even when the receipt counts tokens.
		{"gpt-transcribe", "gpt-transcribe", "application/json", `{"text":"hello","usage":` + tokens + `}`, nil, 75, 0, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := audioCall{model: tc.model, form: tc.form, answer: audioAnswer(200, tc.contentType, tc.response)}.relay(t)
			require.Nil(t, got.err)
			require.Equal(t, tc.want, got.charged)
			require.Equal(t, 1, got.logs, "one consume log per charge")
			require.Equal(t, tc.prompt, got.log.PromptTokens)
			require.Equal(t, tc.completion, got.log.CompletionTokens)
			require.Equal(t, tc.response, got.body)
			requireAudioLabel(t, got.log, tc.estimate)
		})
	}
}

// TestAudioOperatorPricesApplyToTokens proves that a channel's own prices of a
// token-billed audio model apply per token, and that an operator's audio price for
// a model without a known unit is not undercut by the provider's token count.
func TestAudioOperatorPricesApplyToTokens(t *testing.T) {
	const response = `data: {"type":"speech.audio.done","usage":{"input_tokens":100,"output_tokens":1000,"total_tokens":1100}}` + "\n\n"
	answer := audioAnswer(200, "text/event-stream", response)
	got := audioCall{model: "gpt-4o-mini-tts", speech: `"input":"hello"`, answer: answer,
		config: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 2}}.relay(t)
	require.Nil(t, got.err)
	require.EqualValues(t, 100+2000, got.charged)
	requireAudioLabel(t, got.log, "")

	// Ratio 7.5 per character bills 38 for "hello"; the receipt counts 1,100 tokens.
	got = audioCall{model: "house-tts", speech: `"input":"hello"`, answer: answer, config: &model.ModelConfigLocal{Ratio: 7.5}}.relay(t)
	require.Nil(t, got.err)
	require.EqualValues(t, 8250, got.charged)
	requireAudioLabel(t, got.log, "audio_unit_unknown_at_highest_price")
}

// TestAudioFailuresKeepPaidWork proves which failed audio requests are refunded. Only
// a rejection, or a request that never reached the provider, is free; everything
// else keeps the reservation as a labelled charge, and a finished 200 is settled.
func TestAudioFailuresKeepPaidWork(t *testing.T) {
	const speech = `"input":"Hello, this is a test.","response_format":"mp3"`
	const reserved = int64(3 + 46*6)
	for _, tc := range []struct {
		name     string
		answer   http.HandlerFunc
		want     int64
		estimate string
	}{
		{"bad request", audioAnswer(400, "application/json", `{"error":{"message":"no"}}`), 0, ""},
		{"rate limit", audioAnswer(429, "application/json", `{"error":{"message":"no"}}`), 0, ""},
		// The provider may have worked before it answers with one of these.
		{"request timeout", audioAnswer(408, "application/json", `{"error":{"message":"late"}}`), reserved, "retained_reservation_upstream_http_error"},
		{"conflict", audioAnswer(409, "application/json", `{"error":{"message":"busy"}}`), reserved, "retained_reservation_upstream_http_error"},
		{"failed dependency", audioAnswer(424, "application/json", `{"error":{"message":"model"}}`), reserved, "retained_reservation_upstream_http_error"},
		{"closed request", audioAnswer(499, "application/json", `{"error":{"message":"closed"}}`), reserved, "retained_reservation_upstream_http_error"},
		{"server error", audioAnswer(500, "application/json", `{"error":{"message":"oops"}}`), reserved, "retained_reservation_upstream_http_error"},
		{"gateway timeout", audioAnswer(504, "text/plain", "timeout"), reserved, "retained_reservation_upstream_http_error"},
		{"connection lost after the request was sent", func(w http.ResponseWriter, _ *http.Request) {
			panic(http.ErrAbortHandler)
		}, reserved, "retained_reservation_do_request_failed"},
		{"empty 200", audioAnswer(200, "audio/mpeg", ""), reserved, "audio_usage_not_reported"},
		{"error envelope with usage", audioAnswer(200, "application/json", `{"error":{"message":"no"},"usage":{"input_tokens":14,"output_tokens":101,"total_tokens":115}}`), 611, "audio_response_rejected"},
		{"unusable 200", audioAnswer(200, "application/json", `null`), reserved, "audio_usage_not_reported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := audioCall{model: "gpt-4o-mini-tts", speech: speech, answer: tc.answer}.relay(t)
			require.NotNil(t, got.err)
			require.Equal(t, 1, got.calls)
			require.Equal(t, tc.want, got.charged)
			if tc.want == 0 {
				require.Zero(t, got.logs)
				return
			}
			require.Equal(t, 1, got.logs, "a retained charge is visible in the log")
			requireAudioLabel(t, got.log, tc.estimate)
		})
	}

	t.Run("unreachable provider", func(t *testing.T) {
		balance := int64(1_000_000)
		xaiVideoSetup(t, balance, false)
		server := httptest.NewTLSServer(http.NotFoundHandler())
		server.Close()
		c, _, id := protocolContext(t, channeltype.OpenAI, "gpt-4o-mini-tts", "/v1/audio/speech", `{"model":"alias","voice":"alloy",`+speech+`}`, server.URL, balance, 1, false, nil)
		require.NotNil(t, RelayAudioHelper(c, relaymode.AudioSpeech))
		drainCriticalTasks(t)
		SettleTerminalRetainedReservation(c)
		drainCriticalTasks(t)
		require.Equal(t, balance, reloadUserQuota(t))
		require.Zero(t, requestCostQuota(t, id))
	})
}

// TestRetriedAudioReservationIsRefunded proves that a retained reservation of a
// failed attempt is returned when another channel serves the request, so the caller
// pays once.
func TestRetriedAudioReservationIsRefunded(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) { testRetriedAudioReservation(t, status) })
	}
}

// testRetriedAudioReservation fails one attempt and retries it. Parameters: t is the test
// and status the answer of the first provider.
func testRetriedAudioReservation(t *testing.T, status int) {
	t.Helper()
	const balance = int64(1_000_000)
	xaiVideoSetup(t, balance, false)
	server := httptest.NewTLSServer(audioAnswer(status, "application/json", `{"error":{"message":"busy"}}`))
	t.Cleanup(server.Close)
	previous := client.HTTPClient
	client.HTTPClient = server.Client()
	t.Cleanup(func() { client.HTTPClient = previous })
	c, _, id := protocolContext(t, channeltype.OpenAI, "tts-1", "/v1/audio/speech", `{"model":"alias","input":"hello","voice":"alloy"}`, server.URL, balance, 1, false, nil)
	require.NotNil(t, RelayAudioHelper(c, relaymode.AudioSpeech))
	drainCriticalTasks(t)
	require.Equal(t, balance-38, reloadUserQuota(t), "the provider may have worked")
	ResetPerAttemptBillingForRetry(c.Request.Context(), c)
	drainCriticalTasks(t)
	require.Equal(t, balance, reloadUserQuota(t))
	SettleTerminalRetainedReservation(c)
	drainCriticalTasks(t)
	require.Equal(t, balance, reloadUserQuota(t))
	require.Zero(t, requestCostQuota(t, id))
}

// TestAudioSettlementSurvivesDisconnectedClient proves that a client that stops
// reading still pays for the finished speech.
func TestAudioSettlementSurvivesDisconnectedClient(t *testing.T) {
	events := `data: {"type":"speech.audio.delta","audio":"` + base64.StdEncoding.EncodeToString(make([]byte, 60_000)) + `"}` + "\n\n" +
		`data: {"type":"speech.audio.done","usage":{"input_tokens":14,"output_tokens":101,"total_tokens":115}}` + "\n\n"
	got := audioCall{model: "gpt-4o-mini-tts", speech: `"input":"hello","stream_format":"sse"`, answer: audioAnswer(200, "text/event-stream", events),
		writer: func(w gin.ResponseWriter) gin.ResponseWriter { return xaiDisconnectedWriter{ResponseWriter: w} }}.relay(t)
	require.NotNil(t, got.err)
	require.EqualValues(t, 611, got.charged)
	require.Equal(t, 1, got.logs)
	requireAudioLabel(t, got.log, "")
}

// TestInterruptedSpeechPaysForItsText proves that speech whose connection breaks
// pays at least for the given text, because the provider generated it.
func TestInterruptedSpeechPaysForItsText(t *testing.T) {
	got := audioCall{model: "gpt-4o-mini-tts", speech: `"input":"Hello, this is a test.","response_format":"pcm"`, answer: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/pcm")
		w.Header().Set("Content-Length", "480000")
		_, _ = w.Write(make([]byte, 24_000)) // half a second
	}}.relay(t)
	require.NotNil(t, got.err)
	require.EqualValues(t, 3+46*6, got.charged)
	requireAudioLabel(t, got.log, "audio_usage_not_reported")
}

// TestTranscriptionPaysTheReportedRecordingSeconds proves that a receipt in Mistral's
// form, which states the recording as prompt_audio_seconds beside its token counts, is
// charged by those seconds at $0.0035 per minute and not by the uploaded file, which
// lasts two seconds here (https://docs.mistral.ai/api/endpoint/audio/transcriptions).
func TestTranscriptionPaysTheReportedRecordingSeconds(t *testing.T) {
	const usage = `"usage":{"prompt_audio_seconds":60,"prompt_tokens":4,"total_tokens":3264,"completion_tokens":635}`
	for name, tc := range map[string]struct {
		contentType, response string
		form                  map[string]string
		want                  int64
	}{
		"json": {contentType: "application/json", response: `{"model":"voxtral-mini-transcribe-3-0","text":"hello","language":"en","segments":[],` + usage + `}`, want: 1750},
		"event stream": {contentType: "text/event-stream", form: map[string]string{"stream": "true"}, want: 1750,
			response: "event: transcription.done\n" + `data: {"type":"transcription.done","text":"hello","language":"en",` + usage + "}\n\n"},
		"empty seconds": {contentType: "application/json", response: `{"text":"hello","usage":{"prompt_audio_seconds":{},"prompt_tokens":4,"total_tokens":40,"completion_tokens":6}}`, want: 59},
		"empty seconds in an event stream": {contentType: "text/event-stream", form: map[string]string{"stream": "true"}, want: 59,
			response: "event: transcription.done\n" + `data: {"type":"transcription.done","text":"hello","usage":{"prompt_audio_seconds":{},"prompt_tokens":4,"total_tokens":40,"completion_tokens":6}}` + "\n\n"},
		"null seconds": {contentType: "application/json", response: `{"text":"hello","usage":{"prompt_audio_seconds":null,"prompt_tokens":4,"total_tokens":40,"completion_tokens":6}}`, want: 59},
	} {
		t.Run(name, func(t *testing.T) {
			got := audioCall{channel: channeltype.Mistral, model: "voxtral-mini-transcribe-3-0", form: tc.form, answer: audioAnswer(200, tc.contentType, tc.response)}.relay(t)
			require.Nil(t, got.err)
			require.Equal(t, tc.want, got.charged)
			require.Equal(t, 1, got.logs)
			requireAudioLabel(t, got.log, "")
		})
	}
}

// TestSpeechSoldByTheSecond proves that generated speech with a price of 50 quota per
// second pays its measured length, and that speech nobody can measure pays for slow
// speech of the whole text, two seconds here, with a label. The 44 header bytes of the
// file count as audio, and charges are rounded up.
func TestSpeechSoldByTheSecond(t *testing.T) {
	config := &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{UsdPerSecond: 0.0001}}
	for name, tc := range map[string]struct {
		contentType, response, estimate string
		config                          *model.ModelConfigLocal
		want                            int64
	}{
		"measured":            {contentType: "audio/wav", response: string(silentWAV(t, 10)), config: config, want: 501},
		"unknown length":      {contentType: "audio/mpeg", response: "not audio", config: config, want: 100, estimate: "audio_usage_not_reported"},
		"flat operator ratio": {contentType: "audio/wav", response: string(silentWAV(t, 10)), config: &model.ModelConfigLocal{Ratio: 3}, want: 33},
	} {
		t.Run(name, func(t *testing.T) {
			got := audioCall{channel: channeltype.OpenAICompatible, model: "private-voice", speech: `"input":"hello world"`, config: tc.config,
				answer: audioAnswer(200, tc.contentType, tc.response)}.relay(t)
			require.Nil(t, got.err)
			require.Equal(t, tc.want, got.charged)
			require.Equal(t, 1, got.logs)
			require.Equal(t, tc.response, got.body)
			requireAudioLabel(t, got.log, tc.estimate)
		})
	}
}
