package controller

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// replicateChatModel and replicateImageModel are catalog models.
	replicateChatModel  = "meta/meta-llama-3-8b-instruct"
	replicateImageModel = "black-forest-labs/flux-schnell"
	// replicatePNG is a PNG image of one pixel.
	replicatePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
)

// replicateRun is the outcome of one request to the fake Replicate.
type replicateRun struct {
	// Predictions counts the prediction creations and Input is the last input.
	Predictions int32
	Input       map[string]any
	// Status and Reply are what the caller received; Err is the handler result.
	Status int
	Reply  string
	Err    *relaymodel.ErrorWithStatusCode
	// Charge is the quota taken from the user.
	Charge int64
}

// replicateCreateStatus answers a prediction creation as Replicate was observed to
// do. Parameters: input is the prediction input. Returns: 500 for a seed outside 32
// bits, otherwise 201.
func replicateCreateStatus(input map[string]any) int {
	if seed, ok := input["seed"].(float64); ok && (seed > math.MaxInt32 || seed < 0) {
		return http.StatusInternalServerError
	}
	return http.StatusCreated
}

// replicateInvalidInput returns the failed prediction Replicate reports for an empty
// optional text. Parameters: input is the prediction input. Returns: the prediction
// fields, empty for a valid input.
func replicateInvalidInput(input map[string]any) string {
	for _, name := range []string{"prompt_template", "stop_sequences", "system_prompt"} {
		if value, ok := input[name]; ok && value == "" {
			return `"status":"failed","error":"Prediction input failed validation: ` + name + ` has at least 1 characters","metrics":{"total_time":0.006}`
		}
	}
	return ""
}

// runReplicate relays one request to a fake Replicate through the real handler.
// Parameters: t owns the fixtures, path and body are the caller's request, and
// predictions hold the final prediction fields after the ID, one for each attempt the
// relay retry loop would make. Returns: the outcome of the last attempt.
func runReplicate(t *testing.T, path, body string, predictions ...string) replicateRun {
	t.Helper()
	const balance = int64(1_000_000)
	xaiVideoSetup(t, balance, false)
	var run replicateRun
	var created atomic.Int32
	var final atomic.Value
	inputs := make(chan map[string]any, 4)
	mux := http.NewServeMux()
	files := httptest.NewServer(mux)
	t.Cleanup(files.Close)
	mux.HandleFunc("/prediction", func(w http.ResponseWriter, _ *http.Request) {
		answer := strings.ReplaceAll(final.Load().(string), "FILES", files.URL)
		_, _ = fmt.Fprintf(w, `{"id":"p1","created_at":"2026-12-22T15:55:46Z",%s,"urls":{"get":"%s/prediction","stream":"%s/stream"}}`, answer, files.URL, files.URL)
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: output\ndata: Hi\n\nevent: done\ndata: {}\n\n")
	})
	mux.HandleFunc("/out.png", func(w http.ResponseWriter, _ *http.Request) {
		image, _ := base64.StdEncoding.DecodeString(replicatePNG)
		_, _ = w.Write(image)
	})
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		created.Add(1)
		var wire struct {
			Input map[string]any `json:"input"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&wire)
		select {
		case inputs <- wire.Input:
		default:
		}
		if status := replicateCreateStatus(wire.Input); status != http.StatusCreated {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"detail":"An unexpected error ocurred","status":500}`)
			return
		}
		if refused := replicateInvalidInput(wire.Input); refused != "" {
			final.Store(refused)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":"p1","status":"starting","urls":{"get":"%s/prediction"}}`, files.URL)
	}))
	t.Cleanup(provider.Close)
	previous := client.HTTPClient
	client.HTTPClient = imageAttributionRedirect(provider)
	t.Cleanup(func() { client.HTTPClient = previous })

	name := replicateChatModel
	if path == "/v1/images/generations" {
		name = replicateImageModel
	}
	c, recorder, id := protocolContext(t, channeltype.Replicate, name, path, body, "https://api.replicate.com", balance, 1, false, nil)
	responseNamespaceCleanLedger(t, id)
	for attempt, prediction := range predictions {
		if attempt > 0 {
			ResetPerAttemptBillingForRetry(c.Request.Context(), c)
			c.Request.Body = io.NopCloser(strings.NewReader(body))
		}
		final.Store(prediction)
		switch path {
		case "/v1/chat/completions":
			run.Err = RelayTextHelper(c)
		case "/v1/messages":
			run.Err = RelayClaudeMessagesHelper(c)
		case "/v1/responses":
			run.Err = RelayResponseAPIHelper(c)
		default:
			run.Err = RelayImageHelper(c, relaymode.ImagesGenerations)
		}
	}
	drainCriticalTasks(t)
	run.Predictions, run.Status, run.Reply = created.Load(), recorder.Code, recorder.Body.String()
	for len(inputs) > 0 {
		run.Input = <-inputs
	}
	run.Charge = balance - reloadUserQuota(t)
	logs := imageAttributionLogs(t, id)
	if len(logs) > 0 {
		require.EqualValues(t, run.Charge, logs[len(logs)-1].Quota, "the ledger must agree with the debit")
	}
	return run
}

// replicateChatBody renders a chat request. Parameters: path is the API and stream
// asks for a stream. Returns: the body.
func replicateChatBody(path string, stream bool) string {
	if path == "/v1/responses" {
		return fmt.Sprintf(`{"model":"alias","input":"Say hi","max_output_tokens":32,"stream":%t}`, stream)
	}
	return fmt.Sprintf(`{"model":"alias","messages":[{"role":"user","content":"Say hi"}],"max_tokens":32,"stream":%t}`, stream)
}

// TestReplicateChatPredictionLifecycle proves that a plain chat request is a valid
// prediction input in every format, that a failed prediction costs nothing because
// Replicate does not charge for failed runs, and that work which may be charged stays
// charged.
func TestReplicateChatPredictionLifecycle(t *testing.T) {
	const succeeded = `"status":"succeeded","output":["Hi"],"metrics":{"input_token_count":1000,"output_token_count":1000,"predict_time":0.1,"total_time":0.2}`
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, prediction string
				ok, charged      bool
			}{
				{name: "succeeded", prediction: succeeded, ok: true, charged: true},
				{name: "failed", prediction: `"status":"failed","error":"Prediction input failed validation","metrics":{"total_time":0.006}`},
				{name: "failed_while_running", prediction: `"status":"failed","error":"out of memory","metrics":{"predict_time":1.5,"total_time":2}`},
				// A canceled run may be charged, and reported tokens are paid work.
				{name: "canceled", prediction: `"status":"canceled","metrics":{"total_time":1}`, charged: true},
				{name: "failed_with_receipt", prediction: `"status":"failed","error":"late failure","metrics":{"input_token_count":1000,"output_token_count":1000}`, charged: true},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", path, stream, tc.name), func(t *testing.T) {
					run := runReplicate(t, path, replicateChatBody(path, stream), tc.prediction)
					require.EqualValues(t, 1, run.Predictions)
					for _, name := range []string{"prompt_template", "stop_sequences", "system_prompt"} {
						require.NotContains(t, run.Input, name)
					}
					if tc.ok {
						require.Nil(t, run.Err, fmt.Sprint(run.Err))
						require.Contains(t, run.Reply, "Hi")
					} else {
						require.NotNil(t, run.Err)
					}
					if tc.charged {
						require.Positive(t, run.Charge)
					} else {
						require.Zero(t, run.Charge, "Replicate does not charge for a failed run")
					}
				})
			}
		}
	}
}

// TestReplicateImagePredictionLifecycle proves that an image request works without
// response_format, that a URL is refused before Replicate is asked, and that a failed
// prediction is refunded while a canceled one stays charged.
func TestReplicateImagePredictionLifecycle(t *testing.T) {
	const succeeded = `"status":"succeeded","output":["FILES/out.png"],"metrics":{"image_count":1,"predict_time":0.1}`
	for _, tc := range []struct {
		name, fields, prediction string
		status                   int
		predictions              int32
		charged                  bool
	}{
		{name: "default_format", prediction: succeeded, predictions: 1, charged: true},
		{name: "empty_format", fields: `,"response_format":""`, prediction: succeeded, predictions: 1, charged: true},
		{name: "b64_json", fields: `,"response_format":"b64_json"`, prediction: succeeded, predictions: 1, charged: true},
		{name: "url", fields: `,"response_format":"url"`, prediction: succeeded, status: http.StatusBadRequest},
		{name: "two_images", fields: `,"n":2`, prediction: succeeded, status: http.StatusBadRequest},
		{name: "failed", prediction: `"status":"failed","error":"NSFW content detected","metrics":{"predict_time":0.4}`, status: http.StatusInternalServerError, predictions: 1},
		{name: "canceled", prediction: `"status":"canceled"`, status: http.StatusInternalServerError, predictions: 1, charged: true},
		{name: "failed_with_receipt", prediction: `"status":"failed","error":"late","metrics":{"image_count":1}`, status: http.StatusInternalServerError, predictions: 1, charged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runReplicate(t, "/v1/images/generations",
				`{"model":"alias","prompt":"a red cube"`+tc.fields+`}`, tc.prediction)
			require.Equal(t, tc.predictions, run.Predictions, fmt.Sprint(run.Err))
			if tc.status == 0 {
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				var answer struct {
					Data []struct {
						Image []byte `json:"b64_json"` // decodes as an OpenAI client does
					} `json:"data"`
				}
				require.NoError(t, json.Unmarshal([]byte(run.Reply), &answer), run.Reply)
				require.Len(t, answer.Data, 1)
				require.Equal(t, "image/png", http.DetectContentType(answer.Data[0].Image))
			} else {
				require.NotNil(t, run.Err)
				require.Equal(t, tc.status, run.Err.StatusCode, run.Err.Message)
			}
			if tc.charged {
				require.EqualValues(t, 1500, run.Charge)
			} else {
				require.Zero(t, run.Charge)
			}
		})
	}
}

// TestReplicateRetryAfterRefusalIsCharged proves that the refund of a failed attempt
// does not make the image or answer of the next attempt free.
func TestReplicateRetryAfterRefusalIsCharged(t *testing.T) {
	const failed = `"status":"failed","error":"worker lost","metrics":{"total_time":0.1}`
	image := runReplicate(t, "/v1/images/generations", `{"model":"alias","prompt":"a red cube"}`, failed,
		`"status":"succeeded","output":["FILES/out.png"],"metrics":{"image_count":1}`)
	require.Nil(t, image.Err, fmt.Sprint(image.Err))
	require.EqualValues(t, 2, image.Predictions)
	require.EqualValues(t, 1500, image.Charge)

	const answered = `"status":"succeeded","output":["Hi"],"metrics":{"input_token_count":100000,"output_token_count":10}`
	path := "/v1/chat/completions"
	once := runReplicate(t, path, replicateChatBody(path, false), answered)
	twice := runReplicate(t, path, replicateChatBody(path, false), failed, answered)
	require.Nil(t, twice.Err, fmt.Sprint(twice.Err))
	require.Positive(t, once.Charge)
	require.Equal(t, once.Charge, twice.Charge)
}
