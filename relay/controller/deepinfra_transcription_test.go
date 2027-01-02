package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/stretchr/testify/require"
)

func TestDeepInfraOfflineTranscriptionHTTP(t *testing.T) {
	for _, tc := range []struct {
		id, base, target string
		mode             int
		charge           int64
	}{
		{"nvidia/NVIDIA-Nemotron-3.5-Transcribe-30B-A4B", "", "/v1/openai/audio/transcriptions", relaymode.AudioTranscription, 34},
		{"salesforce-sovereign-intelligence/SOV-Transcribe-1", "/v1/openai", "/v1/openai/audio/transcriptions", relaymode.AudioTranscription, 34},
		{"openai/whisper-large-v3", "", "/v1/audio/transcriptions", relaymode.AudioTranscription, 8},
		{"nvidia/NVIDIA-Nemotron-3.5-Transcribe-30B-A4B", "", "", relaymode.AudioTranslation, 0},
		{"salesforce-sovereign-intelligence/SOV-Transcribe-1", "", "", relaymode.AudioTranslation, 0},
	} {
		t.Run(tc.id+tc.target, func(t *testing.T) {
			const balance = int64(10000)
			xaiVideoSetup(t, balance, false)
			var calls atomic.Int32
			seen := make(chan [2]string, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					seen <- [2]string{r.URL.Path, err.Error()}
				} else {
					seen <- [2]string{r.URL.Path, r.FormValue("model")}
				}
				if r.MultipartForm != nil {
					defer r.MultipartForm.RemoveAll()
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"text":"Hello world"}`)
			}))
			defer server.Close()
			previous := client.HTTPClient
			client.HTTPClient = server.Client()
			defer func() { client.HTTPClient = previous }()
			body, ctype := silentAudioForm(t, 2)
			path := "/v1/audio/transcriptions"
			if tc.mode == relaymode.AudioTranslation {
				path = "/v1/audio/translations"
			}
			c, w, id := protocolContext(t, channeltype.DeepInfra, tc.id, path, string(body), server.URL+tc.base, balance, 1, false, nil)
			c.Request.Header.Set("Content-Type", ctype)
			c.Set(ctxkey.ContentType, ctype)
			apiErr := RelayAudioHelper(c, tc.mode)
			drainCriticalTasks(t)
			if tc.mode == relaymode.AudioTranslation {
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				require.Zero(t, calls.Load())
				require.Equal(t, balance, reloadUserQuota(t))
				var costs int64
				require.NoError(t, model.DB.Model(&model.UserRequestCost{}).Where("request_id = ?", id).Count(&costs).Error)
				require.Zero(t, costs)
				return
			}
			require.Nil(t, apiErr)
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, [2]string{tc.target, tc.id}, <-seen)
			require.JSONEq(t, `{"text":"Hello world"}`, w.Body.String())
			require.Equal(t, balance-tc.charge, reloadUserQuota(t))
			require.Equal(t, tc.charge, requestCostQuota(t, id))
		})
	}
}
