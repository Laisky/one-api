package controller

import (
	"bytes"
	"encoding/json"
	"strings"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// convertedClaudeMissingCounters labels a converted answer whose upstream left out
// a token count that had to be made locally.
const convertedClaudeMissingCounters = "converted_claude_usage_missing_counters"

// claudeContentTokens counts what a Claude answer shows. Parameters: content holds
// its blocks and modelName selects the tokenizer. Returns: the tokens of the text,
// thinking and tool calls, and whether thinking text was present.
func claudeContentTokens(content []relaymodel.ClaudeContent, modelName string) (tokens int, reasoningSeen bool) {
	var accumulated strings.Builder
	for _, part := range content {
		accumulated.WriteString(part.Text)
		accumulated.WriteString(part.Thinking)
		accumulated.WriteString(part.Name)
		accumulated.Write(part.Input)
		reasoningSeen = reasoningSeen || part.Thinking != ""
	}
	return openai.CountTokenText(accumulated.String(), modelName), reasoningSeen
}

// completeConvertedClaudeUsage fills in a prompt or output count that the upstream
// of a converted answer left out, and labels the receipt. Counts the upstream did
// report are kept. Parameters: usage is the receipt, completed in place, body the
// converted Claude answer, promptTokens the admitted prompt and modelName the
// tokenizer model. Returns: usage.
func completeConvertedClaudeUsage(usage *relaymodel.Usage, body []byte, promptTokens int, modelName string) *relaymodel.Usage {
	if usage.PromptTokens > 0 && usage.CompletionTokens > 0 {
		return usage
	}
	missing := false
	if usage.PromptTokens <= 0 && promptTokens > 0 && usage.PromptCache != relaymodel.PromptCacheExcluded {
		usage.PromptTokens, missing = promptTokens, true
	}
	if usage.CompletionTokens <= 0 {
		var answer relaymodel.ClaudeResponse
		if json.Unmarshal(body, &answer) == nil {
			if tokens, reasoningSeen := claudeContentTokens(answer.Content, modelName); tokens > 0 {
				usage.CompletionTokens, missing = tokens, true
				usage.OutputEstimate = relaymodel.LocalOutputEstimate(reasoningSeen)
			}
		}
	}
	if missing {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		if usage.BillingEstimateReason == "" {
			usage.BillingEstimateReason = convertedClaudeMissingCounters
		}
	}
	return usage
}

// extractConvertedClaudeSSEUsage shares the bounded response observer used by
// proxy relays. Protocol conversion must not discard message_start input usage,
// nested Responses receipts, OpenAI counters, cache details, or tool arguments.
// Estimated receipts remain labelled for reservation-aware quota settlement.
func extractConvertedClaudeSSEUsage(body []byte, promptTokens int, modelName string) *relaymodel.Usage {
	return relaymodel.ParseResponseUsage(body, promptTokens, func(text string) int {
		return openai.CountTokenText(text, modelName)
	})
}

// usableConvertedMessage reports whether a converted provider answer is a Claude message.
// The converters pass a success answer without any answer in it through unchanged, while
// a finished answer without text is a valid, empty message. Parameters: contentType is
// the media type of the converted answer and body its payload. It returns true for an
// event stream, which reports its own failure.
func usableConvertedMessage(contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return true
	}
	var message struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(body, &message) == nil && message.Type == "message"
}

// convertedClaudeBodyUsage derives billing usage from a converted Claude body
// for converters that record no receipt: a Claude JSON usage object (read with
// the OpenAI-semantics counters those converters emit), an SSE stream, or a
// prompt-only estimate. Missing counters keep the prepared admission quote and
// mark the usage as estimated. Parameters: lg is the request logger, body the
// converted payload, contentType its media type, promptTokens the admission
// estimate, and modelName the upstream model. Returns: the usage to settle.
func convertedClaudeBodyUsage(lg glog.Logger, body []byte, contentType string, promptTokens int, modelName string) *relaymodel.Usage {
	// 1) Try Claude JSON body with usage
	var claudeResp relaymodel.ClaudeResponse
	if parseErr := json.Unmarshal(body, &claudeResp); parseErr != nil {
		// 2) If not Claude JSON, it may be SSE (OpenAI-compatible). Detect and compute from stream text.
		if strings.Contains(strings.ToLower(contentType), "text/event-stream") || bytes.HasPrefix(body, []byte("data:")) || bytes.Contains(body, []byte("\ndata:")) {
			return extractConvertedClaudeSSEUsage(body, promptTokens, modelName)
		}
		// 3) Fallback: estimate prompt only
		return &relaymodel.Usage{
			PromptTokens:          promptTokens,
			CompletionTokens:      0,
			TotalTokens:           promptTokens,
			BillingEstimateReason: "converted_claude_usage_unknown_payload",
			OutputEstimate:        relaymodel.OutputWithoutReasoning,
		}
	}
	if claudeResp.Usage.InputTokens <= 0 && claudeResp.Usage.OutputTokens <= 0 {
		// No receipt provided: preserve the prepared admission quote and
		// mark inferred completion usage so settlement cannot refund uncertain work.
		completion, reasoningSeen := claudeContentTokens(claudeResp.Content, modelName)
		return &relaymodel.Usage{
			PromptTokens:          promptTokens,
			CompletionTokens:      completion,
			TotalTokens:           promptTokens + completion,
			BillingEstimateReason: convertedClaudeMissingCounters,
			OutputEstimate:        relaymodel.LocalOutputEstimate(reasoningSeen),
		}
	}
	usage := &relaymodel.Usage{
		PromptTokens:     claudeResp.Usage.InputTokens,
		CompletionTokens: claudeResp.Usage.OutputTokens,
		TotalTokens:      claudeResp.Usage.InputTokens + claudeResp.Usage.OutputTokens,
	}
	if creation := claudeResp.Usage.CacheCreation; creation != nil {
		usage.CacheWrite5mTokens = creation.Ephemeral5mInputTokens
		usage.CacheWrite1hTokens = creation.Ephemeral1hInputTokens
	} else {
		usage.CacheWrite5mTokens = claudeResp.Usage.CacheCreationInputTokens
	}
	if claudeResp.Usage.CacheReadInputTokens > 0 {
		usage.PromptTokensDetails = &relaymodel.UsagePromptTokensDetails{CachedTokens: claudeResp.Usage.CacheReadInputTokens}
	}
	lg.Debug("using converted Claude body usage for billing",
		zap.Int("input_tokens", usage.PromptTokens),
		zap.Int("output_tokens", usage.CompletionTokens),
		zap.Int("cache_read_input_tokens", claudeResp.Usage.CacheReadInputTokens),
		zap.Int("cache_write_5m_tokens", usage.CacheWrite5mTokens),
		zap.Int("cache_write_1h_tokens", usage.CacheWrite1hTokens),
	)
	return completeConvertedClaudeUsage(usage, body, promptTokens, modelName)
}
