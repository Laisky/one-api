package controller

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

const (
	// safetyCheckKey is the root field that chooses how DeepSeek reviews the content of
	// a request, in its Chat, Responses and Messages APIs alike.
	// https://api-docs.deepseek.com/guides/safety
	safetyCheckKey = "safety_check"
	// refusedInputReason labels the charge for an input that the provider refused and
	// bills. Its error states no tokens, so they are counted here.
	refusedInputReason = "refused_input_not_reported"
)

// planAttemptFields reads the fields of the caller's request that this attempt must state
// to the provider in its own way, whatever the conversion keeps: the content review and
// the choice of models. Parameters: c holds the caller's body, and meta identifies the
// attempt after model mapping and receives them. Returns: a client error for a choice of
// models that cannot be billed.
func planAttemptFields(c *gin.Context, meta *metalib.Meta) *relaymodel.ErrorWithStatusCode {
	meta.SafetyCheck = nil
	if deepseekcompat.UsesDeepSeekAPIContract(meta) {
		body, err := common.GetRequestBody(c)
		if err != nil {
			return openai.ErrorWrapper(errors.Wrap(err, "read the request body"), "read_request_body_failed", http.StatusBadRequest)
		}
		root, err := unmarshalJSONMap(body)
		if err != nil {
			root = nil // a form has no such field; the typed request stands for it
		}
		if review := root[safetyCheckKey]; string(review) != "null" {
			meta.SafetyCheck = review
		}
	}
	return planModelChoice(c, meta)
}

// applySafetyCheck states the content review that the caller chose in a provider request
// that lacks it. Parameters: meta holds the choice and body is the serialized request.
// Returns: the request to send.
func applySafetyCheck(meta *metalib.Meta, body []byte) ([]byte, error) {
	if meta == nil || len(meta.SafetyCheck) == 0 {
		return body, nil
	}
	root, err := unmarshalJSONMap(body)
	if err != nil {
		return nil, errors.Wrap(err, "read the provider request")
	}
	if len(root[safetyCheckKey]) > 0 {
		return body, nil
	}
	root[safetyCheckKey] = meta.SafetyCheck
	encoded, err := json.Marshal(root)
	return encoded, errors.Wrap(err, "encode the provider request")
}

// refusedInputUsage returns the input that the provider bills although it refused it.
// DeepSeek does so, at the price of cached input, when the review that the caller asked
// for rejects the input. The checks that it always makes answer with the same error and
// are not billed. Parameters: m identifies the attempt and resp is the provider's error,
// whose body stays readable. Returns: the counted input, or nil for every other error.
func refusedInputUsage(m *metalib.Meta, resp *http.Response) *relaymodel.Usage {
	if len(m.SafetyCheck) == 0 || resp.StatusCode != http.StatusBadRequest {
		return nil
	}
	var review struct {
		Level string `json:"level"`
	}
	if json.Unmarshal(m.SafetyCheck, &review) != nil || review.Level != "high" {
		return nil
	}
	_, providerErr := peekUpstreamError(resp)
	if providerErr == nil || !strings.Contains(strings.ToLower(providerErr.Message), "content exists risk") {
		return nil
	}
	input := max(m.PromptTokens, 1)
	return &relaymodel.Usage{PromptTokens: input, TotalTokens: input, PromptCache: relaymodel.PromptCacheIncluded,
		PromptTokensDetails:     &relaymodel.UsagePromptTokensDetails{CachedTokens: input},
		BillingUpperBoundReason: refusedInputReason}
}
