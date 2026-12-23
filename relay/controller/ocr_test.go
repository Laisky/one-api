package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/zhipu"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

func init() {
	logger.SetupLogger()
}

// newLayoutParsingContext returns a request context with the given JSON body.
func newLayoutParsingContext(body string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/paas/v4/layout_parsing", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	gmw.SetLogger(c, logger.Logger)
	return c, recorder
}

// TestGetAndValidateOCRRequest covers the fields a client may send and the bodies that are refused.
func TestGetAndValidateOCRRequest(t *testing.T) {
	t.Parallel()
	c, _ := newLayoutParsingContext(`{"model":"glm-ocr","file":"https://example.com/doc.pdf","request_id":"req-123","user_id":"user-abc",` +
		`"return_crop_images":true,"need_layout_visualization":false,"start_page_id":1,"end_page_id":5}`)
	request, err := getAndValidateOCRRequest(c)
	require.NoError(t, err)
	require.Equal(t, &relaymodel.OCRRequest{Model: "glm-ocr", File: "https://example.com/doc.pdf", RequestID: "req-123", UserID: "user-abc",
		ReturnCropImages: new(true), NeedLayoutVisualization: new(false), StartPageID: new(1), EndPageID: new(5)}, request)

	c, _ = newLayoutParsingContext(`{"model":"glm-ocr","file":"https://example.com/test.pdf"}`)
	request, err = getAndValidateOCRRequest(c)
	require.NoError(t, err)
	require.Equal(t, &relaymodel.OCRRequest{Model: "glm-ocr", File: "https://example.com/test.pdf"}, request)

	for body, message := range map[string]string{
		`{"file":"https://example.com/test.pdf"}`: "model",
		`{"model":"glm-ocr"}`:                     "file",
		`{}`:                                      "",
		`not json`:                                "",
	} {
		c, _ := newLayoutParsingContext(body)
		_, err := getAndValidateOCRRequest(c)
		require.ErrorContains(t, err, message, body)
	}
}

// ocrConverter is an OCR adaptor whose conversion fails with err.
type ocrConverter struct {
	adaptor.OCRAdaptor
	err error
}

// ConvertOCRRequest returns the configured conversion error.
func (o ocrConverter) ConvertOCRRequest(*gin.Context, *relaymodel.OCRRequest) (any, error) {
	return nil, o.err
}

// TestPrepareOCRRequestBody proves that the converted request is sent and kept in the
// context, that omitted options stay omitted, and that a conversion error is reported.
func TestPrepareOCRRequestBody(t *testing.T) {
	t.Parallel()
	c, _ := newLayoutParsingContext("")
	request := &relaymodel.OCRRequest{Model: "glm-ocr", File: "https://example.com/file.pdf"}
	body, err := prepareOCRRequestBody(c, &zhipu.Adaptor{}, request)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"glm-ocr","file":"https://example.com/file.pdf"}`, string(body))
	require.NotNil(t, c.MustGet(ctxkey.ConvertedRequest))

	request.ReturnCropImages, request.StartPageID, request.EndPageID, request.RequestID = new(true), new(3), new(8), "req-1"
	body, err = prepareOCRRequestBody(c, &zhipu.Adaptor{}, request)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"glm-ocr","file":"https://example.com/file.pdf","request_id":"req-1",`+
		`"return_crop_images":true,"start_page_id":3,"end_page_id":8}`, string(body))

	_, err = prepareOCRRequestBody(c, ocrConverter{err: errors.New("conversion failed")}, request)
	require.ErrorContains(t, err, "conversion failed")
}

// TestUnsupportedEndpointIsRefunded proves that a channel whose adaptor lacks the endpoint
// refuses the request, before anything is sent, and returns the whole reservation.
func TestUnsupportedEndpointIsRefunded(t *testing.T) {
	for name, tc := range map[string]struct {
		relay func(*gin.Context) *relaymodel.ErrorWithStatusCode
		body  string
	}{
		"ocr_not_supported":         {RelayOCRHelper, `{"model":"fixture-model","file":"https://example.com/a.pdf","start_page_id":1,"end_page_id":1}`},
		"voice_clone_not_supported": {RelayVoiceCloneHelper, `{"model":"fixture-model","voice_name":"v","input":"hello","file_id":"f"}`},
	} {
		t.Run(name, func(t *testing.T) {
			const balance = int64(1_000_000)
			securityAdmissionSetup(t, balance)
			c, _ := newLayoutParsingContext(tc.body)
			c.Set(ctxkey.Id, fallbackUserID)
			c.Set(ctxkey.TokenId, fallbackTokenID)
			c.Set(ctxkey.RequestId, "req_"+name)
			c.Set(ctxkey.ChannelRatio, 1.0)
			metalib.Set2Context(c, &metalib.Meta{UserId: fallbackUserID, TokenId: fallbackTokenID, ChannelId: fallbackChannelID,
				ChannelType: channeltype.OpenAI, APIType: channeltype.ToAPIType(channeltype.OpenAI), StartTime: time.Now()})
			refusal := tc.relay(c)
			require.NotNil(t, refusal)
			require.Equal(t, http.StatusBadRequest, refusal.StatusCode)
			require.Equal(t, name, refusal.Code)
			require.Positive(t, c.GetInt64(ctxkey.PreConsumedQuotaAmount), "control: quota was reserved")
			drainCriticalTasks(t)
			require.Equal(t, balance, reloadUserQuota(t))
		})
	}
}
