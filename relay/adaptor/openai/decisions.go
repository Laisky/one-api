package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
)

// OpenAI's standalone Decisions API (verified 2026-12-22). It answers up to 400
// questions about one shared input and bills input tokens only, at the model's
// uncached, cached, 30-minute cache-write and long-context input rates. It is not
// streamed, has no processing tiers and does not sell 12-hour cache writes.
//
// Sources:
//   - https://developers.openai.com/api/docs/guides/decisions.md
//   - https://developers.openai.com/api/reference/resources/decisions/methods/create.md

// decisionsModels lists the models OpenAI serves on POST /v1/decisions.
var decisionsModels = []string{"gpt-6-luna"}

const (
	// decisionsBaseTokens and decisionsTokensPerQuestion pad the token estimate for
	// the provider's own prompt around the request and around each question, which
	// it bills as input but does not document.
	decisionsBaseTokens        = 64
	decisionsTokensPerQuestion = 32

	// DecisionsUsageMissing labels a charge whose answer reported no usable usage.
	DecisionsUsageMissing = "decisions_usage_missing"
	// DecisionsUsageInconsistent labels a charge whose receipt counts more cached
	// and written tokens than input tokens.
	DecisionsUsageInconsistent = "decisions_usage_inconsistent"
)

// decisionsRequestFields names every documented root member of a Decisions
// request. Any other member is refused: the gateway could not tell whether it
// changes the price or the shape of the answer.
type decisionsRequestFields struct {
	Model              string               `json:"model"`
	Input              json.RawMessage      `json:"input"`
	Questions          []json.RawMessage    `json:"questions"`
	PromptCacheKey     model.PromptCacheKey `json:"prompt_cache_key"`
	PromptCacheOptions json.RawMessage      `json:"prompt_cache_options"`
	SafetyIdentifier   json.RawMessage      `json:"safety_identifier"`
}

// decisionsCacheOptionFields names the documented prompt_cache_options members.
type decisionsCacheOptionFields struct {
	Mode json.RawMessage `json:"mode"`
	TTL  json.RawMessage `json:"ttl"`
}

// DecisionsRequest is one validated POST /v1/decisions body. Root holds the
// client's members unchanged, so the request can be forwarded without
// interpreting its input or questions.
type DecisionsRequest struct {
	Model          string
	PromptCacheKey model.PromptCacheKey
	// CacheWrites reports whether the provider may bill the input as a cache write.
	CacheWrites bool
	Root        map[string]json.RawMessage
	questions   int
}

// SupportsDecisions reports whether a channel serves the Decisions API for a
// model. Parameters: channelType is the relay channel type and modelName the
// mapped provider model ID, matched exactly as the provider does. Returns: true
// only on native OpenAI channels.
func SupportsDecisions(channelType int, modelName string) bool {
	return channelType == channeltype.OpenAI && slices.Contains(decisionsModels, modelName)
}

// ParseDecisionsRequest validates the parts of a Decisions body that decide its
// routing and price; the provider validates the rest. Parameters: body is the
// client's JSON body. Returns: the request, or an error for an unreadable,
// ambiguous or incomplete body, an undocumented member, or a 12-hour cache
// lifetime, which this API does not sell.
func ParseDecisionsRequest(body []byte) (*DecisionsRequest, error) {
	var fields decisionsRequestFields
	request := &DecisionsRequest{}
	if err := decodeDecisionsObject(body, &fields, &request.Root); err != nil {
		return nil, errors.Wrap(err, "invalid Decisions request")
	}
	if isJSONNull(fields.Input) {
		return nil, errors.New("Decisions request must specify input")
	}
	if len(fields.Questions) == 0 {
		return nil, errors.New("Decisions request must specify at least one of questions")
	}
	if raw := fields.PromptCacheOptions; !isJSONNull(raw) {
		var options map[string]json.RawMessage
		if err := decodeDecisionsObject(raw, &decisionsCacheOptionFields{}, &options); err != nil {
			return nil, errors.Wrap(err, "invalid prompt_cache_options")
		}
	}
	intent, err := InspectPromptCacheWriteIntentRoot(request.Root)
	if err != nil {
		return nil, errors.Wrap(err, "inspect prompt-cache controls")
	}
	if intent.Extended {
		return nil, ErrExtendedLifetimeUnsupported()
	}
	request.Model, request.PromptCacheKey = fields.Model, fields.PromptCacheKey
	request.CacheWrites, request.questions = intent.Writes(), len(fields.Questions)
	return request, nil
}

// decodeDecisionsObject decodes one JSON object whose members must all be
// documented and unambiguous. Parameters: body is the object, fields a pointer to
// the struct naming its members and root receives every raw member. Returns: an
// error for malformed JSON, a repeated or case-folded member, or an undocumented
// one.
func decodeDecisionsObject(body []byte, fields any, root *map[string]json.RawMessage) error {
	if err := json.Unmarshal(body, root); err != nil || *root == nil {
		return errors.New("a JSON object is required")
	}
	if err := common.ValidateUnambiguousJSONRootKeys(body, fields); err != nil {
		return errors.Wrap(err, "validate JSON members")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	return errors.Wrap(decoder.Decode(fields), "decode JSON members")
}

// EstimateInputTokens returns a conservative count of the billable input tokens
// for admission. Text is counted with its JSON structure and padded for the
// provider's own prompt. An inline image is measured; any other image counts as
// the largest one the provider documents, because the gateway does not fetch it
// and its content could change. Parameters: ctx carries the request logger and
// modelName is the mapped model. Returns: the estimate, or an error when the
// request cannot be decoded.
func (r *DecisionsRequest) EstimateInputTokens(ctx context.Context, modelName string) (int, error) {
	total := decisionsBaseTokens + r.questions*decisionsTokensPerQuestion
	for _, name := range []string{"input", "questions"} {
		decoder := json.NewDecoder(bytes.NewReader(r.Root[name]))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return 0, errors.Wrapf(err, "decode Decisions %s", name)
		}
		images := takeDecisionsImages(ctx, value, modelName)
		text, err := marshalUnescapedJSON(value)
		if err != nil {
			return 0, errors.Wrapf(err, "encode Decisions %s", name)
		}
		total += images + CountTokenText(string(text), modelName)
	}
	return total, nil
}

// takeDecisionsImages sums the image tokens below value and blanks the counted
// image URLs, so inline image data is not counted as text. The data of an
// input_json part is text, whatever its members are called. Parameters: ctx
// carries the request logger, value is a decoded subtree (modified in place) and
// modelName the mapped model. Returns: the image tokens.
func takeDecisionsImages(ctx context.Context, value any, modelName string) int {
	total := 0
	switch node := value.(type) {
	case []any:
		for _, child := range node {
			total += takeDecisionsImages(ctx, child, modelName)
		}
	case map[string]any:
		if url, ok := node["image_url"].(string); ok {
			detail, _ := node["detail"].(string)
			node["image_url"] = ""
			total += decisionsImageTokens(ctx, url, detail, modelName)
		}
		for key, child := range node {
			if key != "data" || node["type"] != "input_json" {
				total += takeDecisionsImages(ctx, child, modelName)
			}
		}
	}
	return total
}

// decisionsImageTokens estimates one image. Parameters: ctx carries the request
// logger, url is the image or data URL, detail its requested detail and modelName
// the mapped model. Returns: the measured tokens of an inline image, otherwise the
// documented maximum for the detail level.
func decisionsImageTokens(ctx context.Context, url, detail, modelName string) int {
	if strings.HasPrefix(url, "data:") {
		return EstimateImageTokens(ctx, url, detail, modelName)
	}
	return imageEstimationFallback(modelName, detail)
}

// SetModel replaces the model member. Parameter name is the mapped model ID. It
// returns an encoding error.
func (r *DecisionsRequest) SetModel(name string) error {
	encoded, err := json.Marshal(name)
	if err != nil {
		return errors.Wrap(err, "encode Decisions model")
	}
	r.Model, r.Root["model"] = name, encoded
	return nil
}

// Body renders the request for the provider. Parameters: raw is the client's
// body, returned unchanged unless rewritten reports that Root was modified.
// Returns: the JSON body or an encoding error.
func (r *DecisionsRequest) Body(raw []byte, rewritten bool) ([]byte, error) {
	if !rewritten {
		return raw, nil
	}
	body, err := marshalUnescapedJSON(r.Root)
	return body, errors.Wrap(err, "encode Decisions request")
}

// marshalUnescapedJSON encodes value without escaping HTML characters, which
// would change the client's text. Returns: the JSON or a wrapped error.
func marshalUnescapedJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, errors.Wrap(err, "encode JSON")
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// DecisionsHandler forwards a successful Decisions answer unchanged and reads its
// receipt. Parameters: c is the client request and resp the 2xx provider answer,
// whose body is consumed. Returns: the usage, never nil because the provider has
// run the request, flagged with a BillingEstimateReason when it does not state the
// charge, and an error when the answer is unreadable or could not be delivered.
func DecisionsHandler(c *gin.Context, resp *http.Response) (*model.Usage, *model.ErrorWithStatusCode) {
	missing := &model.Usage{BillingEstimateReason: DecisionsUsageMissing}
	body, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil {
		return missing, ErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError)
	}
	if closeErr != nil {
		// The whole answer was read, so delivering and billing it stays correct.
		gmw.GetLogger(c).Warn("close Decisions response body failed", zap.Error(closeErr))
	}
	adaptor.RecordUpstreamResponseCompleted(c, resp)
	var answer struct {
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return missing, ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError)
	}
	usage := parseDecisionsUsage(answer.Usage)

	header := c.Writer.Header()
	for name, values := range resp.Header {
		switch http.CanonicalHeaderKey(name) {
		case "Content-Length", "Transfer-Encoding", "Content-Encoding":
			continue
		}
		for _, value := range values {
			header.Add(name, value)
		}
	}
	header.Set("Content-Type", "application/json")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err := c.Writer.Write(body); err != nil {
		return usage, ErrorWrapper(err, "write_response_body_failed", http.StatusInternalServerError)
	}
	return usage, nil
}

// parseDecisionsUsage reads the usage object of an answer. Parameter raw is the
// JSON value, possibly empty. Returns: the reported usage; without a positive
// input count it carries only DecisionsUsageMissing, and with unreadable or
// contradictory cache counts it is flagged DecisionsUsageInconsistent.
func parseDecisionsUsage(raw json.RawMessage) *model.Usage {
	var receipt ResponseAPIUsage
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.InputTokens <= 0 {
		return &model.Usage{BillingEstimateReason: DecisionsUsageMissing}
	}
	usage := receipt.ToModelUsage()
	usage.PromptCache = model.PromptCacheIncluded
	// ResponseAPIUsage reads a malformed cache count as zero, which could price the
	// input too low, so the documented counts are read again strictly.
	var counts struct {
		Details struct {
			Cached  int64 `json:"cached_tokens"`
			Written int64 `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
	}
	err := json.Unmarshal(raw, &counts)
	cached, written := counts.Details.Cached, counts.Details.Written
	if err != nil || cached < 0 || written < 0 || float64(cached)+float64(written) > float64(usage.PromptTokens) {
		usage.BillingEstimateReason = DecisionsUsageInconsistent
	}
	return usage
}
