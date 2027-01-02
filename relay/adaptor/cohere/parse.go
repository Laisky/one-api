package cohere

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	commonimage "github.com/Laisky/one-api/common/image"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

const parseMaxFileBytes = 20_000_000
const parseMaxPixels = 50_000_000
const parseMaxResponseBytes = 16 << 20

var _ adaptor.OCRAdaptor = (*Adaptor)(nil)

// IsParseModel reports the exact documented image parsing models on Cohere API.
func IsParseModel(name string) bool { return name == "parse-v5.0" || name == "parse-v5.1" }

// ValidateParseRequest rejects unsupported file/page controls before reserving quota.
// The single image is charged as one page. Full byte validation precedes provider dispatch.
func ValidateParseRequest(request *model.OCRRequest) error {
	if err := validateParseShape(request); err != nil {
		return err
	}
	if strings.HasPrefix(request.File, "data:") {
		header, payload, _ := strings.Cut(request.File, ",")
		_, err := validateParseImage(strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64"), payload)
		return err
	}
	return nil
}

// validateParseShape checks the model and input controls without reading image data.
func validateParseShape(request *model.OCRRequest) error {
	if request == nil || !IsParseModel(request.Model) || request.File == "" {
		return errors.New("Cohere Parse requires parse-v5.0 or parse-v5.1 and an image")
	}
	if request.OutputFormat != "" && request.OutputFormat != "markdown" && request.OutputFormat != "blocks" {
		return errors.New("output_format must be markdown or blocks")
	}
	if request.StartPageID != nil || request.EndPageID != nil || request.ReturnCropImages != nil || request.NeedLayoutVisualization != nil || request.RequestID != "" || request.UserID != "" {
		return errors.New("Cohere Parse does not support page selection or Zhipu-specific controls")
	}
	if strings.HasPrefix(request.File, "data:") {
		header, payload, ok := strings.Cut(request.File, ",")
		if !ok || (header != "data:image/png;base64" && header != "data:image/jpeg;base64") || len(payload) > base64.StdEncoding.EncodedLen(parseMaxFileBytes) {
			return errors.New("Cohere Parse requires a PNG or JPEG image data URI within 20 MB")
		}
		return nil
	}
	u, err := url.Parse(request.File)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.HasSuffix(strings.ToLower(u.Path), ".pdf") {
		return errors.New("Cohere Parse accepts image data URIs or public image URLs, not PDFs")
	}
	return nil
}

// ConvertOCRRequest builds native Cohere Parse input. Remote images are fetched
// through the existing guarded, bounded user-content client and forwarded as
// validated bytes; the provider never receives an unchecked URL.
func (*Adaptor) ConvertOCRRequest(c *gin.Context, request *model.OCRRequest) (any, error) {
	if err := validateParseShape(request); err != nil {
		return nil, err
	}
	var mediaType, encoded string
	if strings.HasPrefix(request.File, "data:") {
		header, payload, _ := strings.Cut(request.File, ",")
		mediaType, encoded = strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64"), payload
	} else {
		typ, data, err := commonimage.GetImageFromUrlWithContext(c.Request.Context(), request.File)
		if err != nil {
			return nil, errors.New("unable to retrieve public Cohere Parse image")
		}
		mediaType, _, _ = mime.ParseMediaType(typ)
		encoded = data
	}
	raw, err := validateParseImage(mediaType, encoded)
	if err != nil {
		return nil, err
	}
	return struct {
		Model    string `json:"model"`
		Document struct {
			Type     string `json:"type"`
			ImageURL string `json:"image_url"`
		} `json:"document"`
		OutputFormat string `json:"output_format,omitempty"`
	}{
		Model: request.Model,
		Document: struct {
			Type     string `json:"type"`
			ImageURL string `json:"image_url"`
		}{
			Type: "image_url", ImageURL: "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(raw),
		},
		OutputFormat: request.OutputFormat,
	}, nil
}

// validateParseImage checks encoding and dimensions without decoding large rasters.
func validateParseImage(mediaType, encoded string) ([]byte, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(parseMaxFileBytes) {
		return nil, errors.New("Cohere Parse image exceeds 20 MB")
	}
	if err := commonimage.ValidateInlineImageBase64Size(encoded); err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) > parseMaxFileBytes {
		return nil, errors.New("invalid or oversized Cohere Parse image")
	}
	conf, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || conf.Width <= 0 || conf.Height <= 0 || conf.Width > parseMaxPixels/conf.Height || (format != "jpeg" && format != "png") || mediaType != "image/"+format {
		return nil, errors.New("Cohere Parse requires matching PNG/JPEG data within 50 megapixels")
	}
	// 16-bit RGBA can require eight bytes per pixel. Conservatively reserve
	// four bytes for other supported formats, including indexed PNGs.
	bytesPerPixel := 4
	switch conf.ColorModel {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		bytesPerPixel = 8
	}
	if conf.Width > (200_000_000/bytesPerPixel)/conf.Height {
		return nil, errors.New("Cohere Parse decoded image exceeds 200 MB")
	}
	return raw, nil
}

// parsePageReceipt reads only provider-billed pages, never the number of output
// page objects or inferred token counts. Valid unexpected positive counts are
// still priced by the controller as measured, with an exceeds-allowance flag.
func parsePageReceipt(body []byte) *model.OCRReceipt {
	var envelope struct {
		Meta json.RawMessage `json:"meta"`
	}
	var metadata struct {
		BilledUnits json.RawMessage `json:"billed_units"`
	}
	var units struct {
		Pages json.RawMessage `json:"pages"`
	}
	if !json.Valid(body) || len(bytes.TrimSpace(body)) == 0 || bytes.TrimSpace(body)[0] != '{' {
		return model.UnreadableOCRReceipt()
	}
	receipt := &model.OCRReceipt{UsageProblem: model.OCRReceiptMissing, PagesProblem: model.OCRReceiptMissing}
	for _, level := range []struct {
		raw    *json.RawMessage
		target any
	}{
		{nil, &envelope}, {&envelope.Meta, &metadata}, {&metadata.BilledUnits, &units},
	} {
		rawLevel := body
		if level.raw != nil {
			rawLevel = *level.raw
		}
		trimmed := bytes.TrimSpace(rawLevel)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return receipt
		}
		if trimmed[0] != '{' || json.Unmarshal(trimmed, level.target) != nil ||
			common.ValidateUnambiguousJSONRootKeys(trimmed, level.target) != nil {
			receipt.PagesProblem = model.OCRReceiptInvalid
			return receipt
		}
	}
	raw := units.Pages
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return receipt
	}
	count, valid := parseCohereCount(raw)
	if !valid || count <= 0 {
		receipt.PagesProblem = model.OCRReceiptInvalid
	} else if count > model.MaxOCRReceiptPages {
		receipt.PagesProblem = model.OCRReceiptOverflow
	} else {
		receipt.Pages, receipt.PagesProblem = count, ""
	}
	return receipt
}

// DoOCRResponse passes through Cohere native Markdown/blocks without discarding
// bounding boxes, images, unknown fields or finish reason. Accepted work always
// returns its receipt even if downstream delivery fails.
func (*Adaptor) DoOCRResponse(c *gin.Context, resp *http.Response, _ *meta.Meta) (*model.OCRReceipt, *model.ErrorWithStatusCode) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, parseMaxResponseBytes+1))
	receipt := parsePageReceipt(body)
	if err != nil || len(body) > parseMaxResponseBytes || receipt.UsageProblem == model.OCRReceiptUnreadable {
		return receipt, openai.ErrorWrapper(errors.New("unreadable Cohere Parse response"), "read_response_body_failed", http.StatusInternalServerError)
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err := c.Writer.Write(body); err != nil {
		return receipt, openai.ErrorWrapper(err, "write_response_body_failed", http.StatusInternalServerError)
	}
	return receipt, nil
}
