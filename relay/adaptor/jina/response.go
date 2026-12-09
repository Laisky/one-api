package jina

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// normalizeSearchResponse preserves opaque vectors/results while normalizing
// usage. Valid receipt evidence survives a malformed results/data envelope.
// Duplicate keys, missing usage and invalid counters never become a zero bill.
func normalizeSearchResponse(body []byte, mode int) ([]byte, *model.Usage, error) {
	payload, err := uniqueObject(body)
	if err != nil {
		return nil, nil, errors.Wrap(err, "decode jina search response")
	}
	fields, err := uniqueObject(payload["usage"])
	if err != nil {
		return nil, nil, errors.Wrap(err, "decode jina search usage")
	}
	total, err := tokenCount(fields, "total_tokens")
	if err != nil {
		return nil, nil, errors.Wrap(err, "decode jina search total tokens")
	}
	usage := &model.Usage{PromptTokens: total, TotalTokens: total}
	if mode == relaymode.Embeddings {
		usage.PromptTokensDetails = embeddingModalityBreakdown(fields)
	}
	resultKey := "data"
	if mode == relaymode.Rerank {
		resultKey = "results"
	}
	if raw := bytes.TrimSpace(payload[resultKey]); len(raw) == 0 || raw[0] != '[' {
		return nil, usage, errors.Errorf("jina response has no %s array", resultKey)
	}
	fields["prompt_tokens"] = json.RawMessage(strconv.Itoa(total))
	fields["completion_tokens"] = json.RawMessage("0")
	usageJSON, err := json.Marshal(fields)
	if err != nil {
		return nil, usage, errors.Wrap(err, "encode jina usage")
	}
	payload["usage"] = usageJSON
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, usage, errors.Wrap(err, "encode jina search response")
	}
	return encoded, usage, nil
}

// handleSearchResponse bounds reads, preserves known billed usage on errors and
// emits normalized JSON once. Unknown/zero usage for an admitted nonempty input
// retains a labelled conservative allowance instead of making work free.
func handleSearchResponse(c *gin.Context, resp *http.Response, mode int) (usage *model.Usage, apiErr *model.ErrorWithStatusCode) {
	if resp == nil || resp.Body == nil {
		return EstimatedUsage(c, "jina_missing_search_body"), openai.ErrorWrapper(errors.New("jina response body is nil"), "invalid_upstream_response", http.StatusBadGateway)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil && apiErr == nil {
			apiErr = openai.ErrorWrapper(errors.Wrap(err, "close jina search body"), "invalid_upstream_response", http.StatusBadGateway)
		}
	}()
	const bodyLimit = 64 * 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil || len(body) > bodyLimit {
		if err == nil {
			err = errors.New("jina response exceeds 64 MiB limit")
		}
		usage = mergeReceiptEstimate(EstimatedUsage(c, "jina_unreadable_search_body"), partialReceiptEvidence(body), true)
		return usage, openai.ErrorWrapper(err, "read_response_body_failed", http.StatusBadGateway)
	}
	encoded, usage, err := normalizeSearchResponse(body, mode)
	if usage == nil || usage.TotalTokens == 0 {
		if estimate := EstimatedUsage(c, "jina_missing_invalid_or_zero_search_usage"); estimate != nil {
			usage = mergeReceiptEstimate(estimate, partialReceiptEvidence(body), true)
			if err == nil {
				err = errors.New("jina returned zero usage for nonempty admitted input")
			}
		}
	}
	if err != nil {
		return usage, openai.ErrorWrapper(err, "invalid_upstream_response", http.StatusBadGateway)
	}
	c.Data(resp.StatusCode, "application/json", encoded)
	return usage, nil
}

// embeddingModalityBreakdown returns the per-modality split of a Jina embedding
// receipt, which multimodal v5-omni responses publish as total_tokens =
// prompt_tokens (text) + image_tokens + audio_tokens + video_tokens. A receipt
// without a non-null modality count has no breakdown (its prompt_tokens equals
// total_tokens even for image input), so it returns nil. A malformed modality
// count also returns nil: untrusted attribution must never lower a charge, and
// unattributed tokens are priced at the highest applicable modality price. An
// invalid prompt_tokens leaves text unattributed for the same reason.
func embeddingModalityBreakdown(fields map[string]json.RawMessage) *model.UsagePromptTokensDetails {
	details := &model.UsagePromptTokensDetails{}
	found := false
	for _, bucket := range []struct {
		key    string
		target *int
	}{{"image_tokens", &details.ImageTokens}, {"audio_tokens", &details.AudioTokens}, {"video_tokens", &details.VideoTokens}} {
		raw, ok := fields[bucket.key]
		if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		count, err := tokenCount(fields, bucket.key)
		if err != nil {
			return nil
		}
		*bucket.target = count
		found = true
	}
	if !found {
		return nil
	}
	if text, err := tokenCount(fields, "prompt_tokens"); err == nil {
		details.TextTokens = text
	}
	return details
}
