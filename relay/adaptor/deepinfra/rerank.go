package deepinfra

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

const (
	rerankDocumentsContextKey = "deepinfra_rerank_documents"
	rerankTopNContextKey      = "deepinfra_rerank_top_n"
)

type upstreamRerankRequest struct {
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type pairedRerankRequest struct {
	Queries   []string `json:"queries"`
	Documents []string `json:"documents"`
}

type upstreamRerankResponse struct {
	Scores      []float64 `json:"scores"`
	InputTokens *int      `json:"input_tokens"`
}

// PairedRerankContext reports the published per-pair context for exact current
// DeepInfra native rerank models. Unknown/private model contracts remain untouched.
func PairedRerankContext(name string) int {
	switch name {
	case "Qwen/Qwen3-Reranker-0.6B", "Qwen/Qwen3-Reranker-4B", "Qwen/Qwen3-Reranker-8B", "nvidia/Nemotron-3.5-Rerank-8B-BF16":
		return 32768
	case "nvidia/llama-nemotron-rerank-vl-1b-v2":
		return 10240
	default:
		return 0
	}
}

// QuotePairedRerank validates the exact provider pair contract and reserves at most
// the documented context per pair. A shared query is billed for every pair;
// the actual provider input_tokens receipt reconciles this conservative bound.
func QuotePairedRerank(request *model.RerankRequest) (int, error) {
	if request == nil || PairedRerankContext(request.Model) == 0 {
		return 0, errors.New("unknown paired rerank model")
	}
	if strings.TrimSpace(request.Query) == "" || len(request.Documents) == 0 || len(request.Documents) > 1024 {
		return 0, errors.New("rerank requires a query and 1 to 1024 documents")
	}
	if request.HasStructuredInput() || request.MaxTokensPerDoc != nil || request.Priority != nil {
		return 0, errors.New("DeepInfra paired rerank supports text pairs, not structured documents, priority or max_tokens_per_doc")
	}
	if request.TopN != nil && (*request.TopN <= 0 || *request.TopN > len(request.Documents)) {
		return 0, errors.New("top_n must be in the document range")
	}
	// Do not let repeating the query amplify one admitted request into an
	// unbounded upstream body. JSON escaping can expand a byte by at most six.
	bytes := int64(len(request.Query)) * int64(len(request.Documents))
	for _, doc := range request.Documents {
		bytes += int64(len(doc))
	}
	limit := int64(config.MaxRequestBodySizeMB) * 1024 * 1024
	if limit <= 0 {
		limit = 128 * 1024 * 1024
	}
	if bytes > limit/6-int64(len(request.Documents))*4 {
		return 0, errors.New("expanded rerank request is too large")
	}
	return PairedRerankContext(request.Model) * len(request.Documents), nil
}

type canonicalRerankResponse struct {
	Object string                  `json:"object"`
	Model  string                  `json:"model,omitempty"`
	Data   []canonicalRerankResult `json:"data"`
	Usage  *model.Usage            `json:"usage,omitempty"`
}

type canonicalRerankResult struct {
	Index          int     `json:"index"`
	RelevanceScore float64 `json:"relevance_score"`
	Document       string  `json:"document,omitempty"`
}

// ConvertRerankRequest converts one-api's canonical rerank DTO to DeepInfra's
// paired {queries, documents} request for current exact models, or the
// historical request contract for unknown/private models. It preserves response shaping state.
func (a *Adaptor) ConvertRerankRequest(c *gin.Context, request *model.RerankRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	if strings.TrimSpace(request.Query) == "" {
		return nil, errors.New("rerank query is empty")
	}
	if len(request.Documents) == 0 {
		return nil, errors.New("rerank documents are empty")
	}
	if request.MaxTokensPerDoc != nil {
		return nil, errors.New("DeepInfra rerank does not support max_tokens_per_doc")
	}
	if request.Priority != nil {
		return nil, errors.New("DeepInfra rerank does not support priority")
	}

	topN := len(request.Documents)
	if request.TopN != nil {
		if *request.TopN <= 0 {
			return nil, errors.New("top_n must be greater than zero")
		}
		if *request.TopN > len(request.Documents) {
			return nil, errors.New("top_n cannot exceed the number of documents")
		}
		topN = *request.TopN
	}

	documents := append([]string(nil), request.Documents...)
	if c != nil {
		c.Set(rerankDocumentsContextKey, documents)
		c.Set(rerankTopNContextKey, topN)
	}
	if PairedRerankContext(request.Model) > 0 {
		if _, err := QuotePairedRerank(request); err != nil {
			return nil, err
		}
		queries := make([]string, len(documents))
		for i := range queries {
			queries[i] = request.Query
		}
		return &pairedRerankRequest{Queries: queries, Documents: documents}, nil
	}
	return &upstreamRerankRequest{
		Query:     request.Query,
		Documents: documents,
	}, nil
}

// handleRerankResponse converts DeepInfra's score vector into the canonical
// sorted rerank list while retaining original document indexes.
func handleRerankResponse(c *gin.Context, resp *http.Response, modelName string, promptTokens int) (*model.ErrorWithStatusCode, *model.Usage) {
	if c == nil {
		return openai_compatible.ErrorWrapper(errors.New("gin context is nil"), "invalid_context", http.StatusInternalServerError), nil
	}
	if resp == nil || resp.Body == nil {
		return openai_compatible.ErrorWrapper(errors.New("upstream response is nil"), "invalid_response", http.StatusInternalServerError), nil
	}

	paired := PairedRerankContext(modelName) > 0
	usage := &model.Usage{PromptTokens: promptTokens, TotalTokens: promptTokens}
	var failedUsage *model.Usage
	if paired && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		usage.BillingEstimateReason = "deepinfra_rerank_receipt_missing_or_invalid"
		failedUsage = usage
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return openai_compatible.ErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError), failedUsage
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		return openai_compatible.ErrorWrapper(closeErr, "close_response_body_failed", http.StatusInternalServerError), failedUsage
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return buildDeepInfraError(body, resp.StatusCode), nil
	}

	var upstream upstreamRerankResponse
	if err := json.Unmarshal(body, &upstream); err != nil {
		if paired {
			return openai_compatible.ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusBadGateway), usage
		}
		return openai_compatible.ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}
	if paired && upstream.InputTokens != nil && *upstream.InputTokens > 0 && *upstream.InputTokens <= promptTokens {
		usage = &model.Usage{PromptTokens: *upstream.InputTokens, TotalTokens: *upstream.InputTokens}
		failedUsage = usage
	}

	documents, ok := c.Get(rerankDocumentsContextKey)
	if !ok {
		return openai_compatible.ErrorWrapper(errors.New("rerank documents are missing from request context"), "missing_rerank_context", http.StatusInternalServerError), failedUsage
	}
	documentList, ok := documents.([]string)
	if !ok {
		return openai_compatible.ErrorWrapper(errors.New("rerank documents have an invalid context type"), "invalid_rerank_context", http.StatusInternalServerError), failedUsage
	}
	invalidScore := false
	for _, score := range upstream.Scores {
		if math.IsNaN(score) || math.IsInf(score, 0) {
			invalidScore = true
		}
	}
	if len(upstream.Scores) != len(documentList) || invalidScore {
		return openai_compatible.ErrorWrapper(
			errors.Errorf("DeepInfra returned %d scores for %d documents", len(upstream.Scores), len(documentList)),
			"invalid_rerank_response",
			http.StatusBadGateway,
		), failedUsage
	}

	results := make([]canonicalRerankResult, 0, len(documentList))
	for index, score := range upstream.Scores {
		results = append(results, canonicalRerankResult{
			Index:          index,
			RelevanceScore: score,
			Document:       documentList[index],
		})
	}
	sort.SliceStable(results, func(left, right int) bool {
		return results[left].RelevanceScore > results[right].RelevanceScore
	})

	topN := len(results)
	if value, exists := c.Get(rerankTopNContextKey); exists {
		if requestedTopN, valid := value.(int); valid && requestedTopN > 0 && requestedTopN < topN {
			topN = requestedTopN
		}
	}
	results = results[:topN]

	c.JSON(resp.StatusCode, canonicalRerankResponse{
		Object: "list",
		Model:  modelName,
		Data:   results,
		Usage:  usage,
	})
	return nil, usage
}

// buildDeepInfraError normalizes DeepInfra's error and validation envelopes.
func buildDeepInfraError(body []byte, statusCode int) *model.ErrorWithStatusCode {
	var envelope struct {
		Error   *model.Error    `json:"error,omitempty"`
		Message string          `json:"message,omitempty"`
		Detail  json.RawMessage `json:"detail,omitempty"`
	}
	_ = json.Unmarshal(body, &envelope)

	message := strings.TrimSpace(envelope.Message)
	errorType := model.ErrorType("deepinfra_error")
	var code any = statusCode
	if envelope.Error != nil {
		if value := strings.TrimSpace(envelope.Error.Message); value != "" {
			message = value
		}
		if value := strings.TrimSpace(string(envelope.Error.Type)); value != "" {
			errorType = model.ErrorType(value)
		}
		if envelope.Error.Code != nil {
			code = envelope.Error.Code
		}
	}
	if message == "" {
		message = detailMessage(envelope.Detail)
	}
	if message == "" {
		message = http.StatusText(statusCode)
	}

	// Every field describes the provider's answer, so the error is provider-marked.
	return model.NewUpstreamError(statusCode, message, errorType, code)
}

// detailMessage renders FastAPI-style detail strings or validation issue arrays.
func detailMessage(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}

	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}

	var issues []struct {
		Message string `json:"msg"`
		Type    string `json:"type"`
	}
	if json.Unmarshal(raw, &issues) == nil {
		messages := make([]string, 0, len(issues))
		for _, issue := range issues {
			message := strings.TrimSpace(issue.Message)
			if message == "" {
				message = strings.TrimSpace(issue.Type)
			}
			if message != "" {
				messages = append(messages, message)
			}
		}
		return strings.Join(messages, "; ")
	}

	// Any other detail is unrecognized provider data; never echo its raw JSON.
	return ""
}
