package cohere

import (
	"encoding/json"
	stderrors "errors"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

type RerankRequest struct {
	Model           string          `json:"model"`
	Query           string          `json:"query"`
	Documents       []string        `json:"documents"`
	TopN            *int            `json:"top_n,omitempty"`
	MaxTokensPerDoc *int            `json:"max_tokens_per_doc,omitempty"`
	Priority        *int            `json:"priority,omitempty"`
	RelevantSpans   json.RawMessage `json:"relevant_spans,omitempty"`
}

type RerankResult struct {
	Index          int             `json:"index"`
	RelevanceScore float64         `json:"relevance_score"`
	RelevantSpans  json.RawMessage `json:"relevant_spans,omitempty"`
}

type RerankTokenUsage struct {
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
	CachedTokens float64 `json:"cached_tokens,omitempty"`
}

type RerankBilledUnits struct {
	SearchUnits      int `json:"search_units,omitempty"`
	InputTokens      int `json:"input_tokens,omitempty"`
	receiptReason    string
	inputTokenReason string
}

type RerankAPIVersion struct {
	Version        string `json:"version"`
	IsExperimental bool   `json:"is_experimental"`
}

type RerankMeta struct {
	APIVersion  *RerankAPIVersion  `json:"api_version,omitempty"`
	BilledUnits *RerankBilledUnits `json:"billed_units,omitempty"`
	Tokens      *RerankTokenUsage  `json:"tokens,omitempty"`
}

type RerankResponse struct {
	Object   string         `json:"object,omitempty"`
	Model    string         `json:"model,omitempty"`
	ID       string         `json:"id,omitempty"`
	Results  []RerankResult `json:"results,omitempty"`
	Meta     *RerankMeta    `json:"meta,omitempty"`
	Warnings []string       `json:"warnings,omitempty"`
	Usage    *model.Usage   `json:"usage,omitempty"`
	Message  string         `json:"message,omitempty"`
}

type RerankErrorInfo struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

type RerankErrorResponse struct {
	Message string           `json:"message"`
	Error   *RerankErrorInfo `json:"error"`
}

// ValidateRerankRelevantSpans accepts only the documented Rerank 5 settings
// object. The provider validates individual option values and supported keys.
func ValidateRerankRelevantSpans(request *model.RerankRequest) error {
	if len(request.RelevantSpans) != 0 {
		var spans map[string]json.RawMessage
		if !IsTokenPricedRerank(request.Model) || json.Unmarshal(request.RelevantSpans, &spans) != nil || spans == nil {
			return errors.New("relevant_spans requires a Cohere Rerank 5 settings object")
		}
	}
	return nil
}

// ConvertRerankRequest normalizes a rerank request into Cohere's payload format.
func ConvertRerankRequest(request model.RerankRequest) (*RerankRequest, error) {
	query := strings.TrimSpace(request.Query)
	if query == "" {
		return nil, errors.New("rerank query is empty")
	}
	if len(request.Documents) == 0 {
		return nil, errors.New("rerank documents are empty")
	}

	if err := ValidateRerankRelevantSpans(&request); err != nil {
		return nil, err
	}

	return &RerankRequest{
		Model:           request.Model,
		Query:           query,
		Documents:       append([]string(nil), request.Documents...),
		TopN:            request.TopN,
		MaxTokensPerDoc: request.MaxTokensPerDoc,
		Priority:        request.Priority,
		RelevantSpans:   append(json.RawMessage(nil), request.RelevantSpans...),
	}, nil
}

// RerankHandler adapts Cohere rerank responses and preserves accounting evidence
// after accepted work, including failed transport, decoding, or client delivery.
func RerankHandler(c *gin.Context, resp *http.Response, meta *meta.Meta) (*model.ErrorWithStatusCode, *model.Usage) {
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	transportErr := stderrors.Join(readErr, closeErr)

	if resp.StatusCode != http.StatusOK {
		if transportErr != nil {
			return openai.ErrorWrapper(errors.WithStack(transportErr), "read_response_body_failed", http.StatusInternalServerError), nil
		}
		return buildRerankError(body, resp.StatusCode), nil
	}

	var cohereResponse RerankResponse
	if decodeErr := json.Unmarshal(body, &cohereResponse); decodeErr != nil {
		envelope, receiptErr := decodeRerankBillingEnvelope(body)
		usage := deriveRerankUsage(meta, envelope)
		if !hasMeasuredRerankReceipt(meta, usage) {
			usage.BillingEstimateReason = "cohere_rerank_response_incomplete"
		}
		return openai.ErrorWrapper(errors.WithStack(stderrors.Join(decodeErr, transportErr, receiptErr)), "unmarshal_response_body_failed", http.StatusInternalServerError), usage
	}

	usage := deriveRerankUsage(meta, &cohereResponse)
	if transportErr != nil {
		code := "close_response_body_failed"
		if readErr != nil {
			code = "read_response_body_failed"
		}
		return openai.ErrorWrapper(errors.WithStack(transportErr), code, http.StatusInternalServerError), usage
	}
	// Do not turn a malformed or absent receipt into a fabricated measured zero
	// in the public response. The internal usage retains its missing/invalid state.
	if cohereResponse.Meta != nil && !hasMeasuredRerankReceipt(meta, usage) {
		cohereResponse.Meta.BilledUnits = nil
	}
	cohereResponse.Usage = usage
	if meta != nil {
		cohereResponse.Model = meta.ActualModelName
	}
	if cohereResponse.Object == "" {
		cohereResponse.Object = "cohere.rerank"
	}

	responseBytes, err := json.Marshal(cohereResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "marshal_response_body_failed", http.StatusInternalServerError), usage
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err = c.Writer.Write(responseBytes); err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "write_response_body_failed", http.StatusInternalServerError), usage
	}

	return nil, usage
}

// buildRerankError returns the provider's error without creating usage evidence
// for a request that the provider rejected.
func buildRerankError(body []byte, statusCode int) *model.ErrorWithStatusCode {
	var errResp RerankErrorResponse
	_ = json.Unmarshal(body, &errResp)

	message := strings.TrimSpace(errResp.Message)
	errType := model.ErrorType("cohere_rerank_error")
	var code any = statusCode
	if errResp.Error != nil {
		if strings.TrimSpace(errResp.Error.Message) != "" {
			message = strings.TrimSpace(errResp.Error.Message)
		}
		if strings.TrimSpace(errResp.Error.Type) != "" {
			errType = model.ErrorType(errResp.Error.Type)
		}
		if errResp.Error.Code != nil {
			code = errResp.Error.Code
		}
	}
	if message == "" {
		message = http.StatusText(statusCode)
	}

	// Every field describes the provider's answer, so the error is provider-marked.
	return model.NewUpstreamError(statusCode, message, errType, code)
}

// hasMeasuredRerankReceipt identifies the authoritative dimension for the model.
func hasMeasuredRerankReceipt(meta *meta.Meta, usage *model.Usage) bool {
	if meta != nil && IsTokenPricedRerank(meta.ActualModelName) {
		return usage.BillingEstimateReason == "" && usage.PromptTokens > 0
	}
	return usage.BilledSearchUnits != nil && *usage.BilledSearchUnits > 0
}

// deriveRerankUsage keeps the search meter independent from token usage. A nil
// search pointer means missing, zero means invalid, and only a positive count is
// billable. The controller applies this dimension only to search-priced requests.
func deriveRerankUsage(meta *meta.Meta, resp *RerankResponse) *model.Usage {
	promptTokens := 0
	if meta != nil {
		promptTokens = meta.PromptTokens
	}
	usage := &model.Usage{
		PromptTokens: promptTokens,
		TotalTokens:  promptTokens,
	}

	if meta != nil && IsTokenPricedRerank(meta.ActualModelName) {
		usage.BillingEstimateReason = cohereInputTokensMissing
		if resp != nil && resp.Meta != nil && resp.Meta.BilledUnits != nil {
			units := resp.Meta.BilledUnits
			if units.inputTokenReason == "" && units.InputTokens > 0 {
				usage.PromptTokens = units.InputTokens
				usage.TotalTokens = units.InputTokens
				usage.BillingEstimateReason = ""
			} else if units.inputTokenReason != "" {
				usage.BillingEstimateReason = units.inputTokenReason
			}
		}
		return usage
	}

	if resp != nil && resp.Meta != nil {
		if units := resp.Meta.BilledUnits; units != nil && units.receiptReason != cohereSearchUnitsMissing {
			count := int64(units.SearchUnits)
			usage.BilledSearchUnits = &count
		}
	}
	if resp != nil && resp.Meta != nil && resp.Meta.Tokens != nil {
		tokens := resp.Meta.Tokens
		if tokens.InputTokens > 0 {
			usage.PromptTokens = tokens.InputTokens
		}
		if tokens.OutputTokens > 0 {
			usage.CompletionTokens = tokens.OutputTokens
		}
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		if tokens.CachedTokens > 0 {
			usage.PromptTokensDetails = &model.UsagePromptTokensDetails{
				CachedTokens: int(math.Round(tokens.CachedTokens)),
			}
		}
	}

	return usage
}
