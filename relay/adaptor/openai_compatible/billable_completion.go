package openai_compatible

import (
	"strings"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/relay/model"
)

// VisibleOutput is the locally counted output of an answer.
type VisibleOutput struct {
	// Tokens counts the text, the shown reasoning and the tool calls.
	Tokens int
	// Reasoning states whether the answer showed reasoning text.
	Reasoning bool
}

// CompleteUsage finishes a provider's usage before the client and the ledger see
// it. Provider counts always win over local ones: tokens that only total_tokens
// contains are restated, a missing counter is derived from the total when the other
// one is known, and only what is still missing is counted locally. A local count
// labels the usage as an estimate. Parameters: logger records the estimate, usage is
// the provider's report (zero when there was none), promptTokens the admitted
// prompt, visible the local count of the whole answer, and modelName the model for
// diagnostics. Returns: the finished usage.
func CompleteUsage(logger glog.Logger, usage model.Usage, promptTokens int, visible VisibleOutput, modelName string) model.Usage {
	if usage.PromptTokens <= 0 {
		usage.PromptTokens = 0
		if usage.CompletionTokens > 0 && usage.TotalTokens > usage.CompletionTokens {
			usage.PromptTokens = usage.TotalTokens - usage.CompletionTokens
		} else {
			usage.PromptTokens = max(promptTokens, 0)
			usage.BillingEstimateReason = "response_usage_missing_prompt"
		}
	}
	usage.RestateFromTotal()
	if usage.CompletionTokens <= 0 {
		usage.CompletionTokens = max(visible.Tokens, 0)
		usage.OutputEstimate = model.LocalOutputEstimate(visible.Reasoning)
		if remainder := usage.TotalTokens - usage.PromptTokens; remainder > 0 && remainder >= usage.CompletionTokens {
			usage.CompletionTokens, usage.OutputEstimate = remainder, model.OutputReported
		}
		usage.BillingEstimateReason = "response_usage_missing_completion"
		logger.Warn("estimating completion from original billable response",
			zap.String("model", modelName), zap.Int("completion_tokens", usage.CompletionTokens))
	}
	if usage.TotalTokens < usage.PromptTokens+usage.CompletionTokens {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	// Promote any top-level cached_tokens (e.g. StepFun) into the nested
	// prompt_tokens_details.cached_tokens field so downstream billing applies
	// the cache-hit ratio. No-op for OpenAI-shaped responses.
	usage.NormalizeCachedTokens()
	usage.NormalizeCacheWriteTokens()
	logger.Debug("finalized chat usage",
		zap.Int("prompt_tokens", usage.PromptTokens),
		zap.Int("completion_tokens", usage.CompletionTokens),
		zap.Int("total_tokens", usage.TotalTokens),
		zap.String("estimate_reason", usage.BillingEstimateReason))
	return usage
}

// originalVisibleOutput counts an answer before any client-facing rewriting.
// Parameters: choices are the parsed choices and modelName selects the tokenizer.
// Returns: the count of estimateOriginalCompletionTokens and whether any choice
// showed reasoning, in a reasoning field or a think block.
func originalVisibleOutput(choices []TextResponseChoice, modelName string) VisibleOutput {
	visible := VisibleOutput{Tokens: estimateOriginalCompletionTokens(choices, modelName)}
	for i := range choices {
		message := &choices[i].Message
		thinking, _ := ExtractThinkingContent(message.StringContent())
		if thinking != "" || message.ReasoningText() != "" {
			visible.Reasoning = true
		}
	}
	return visible
}

// estimateOriginalCompletionTokens measures an immutable response before any
// client-facing reasoning extraction or alias normalization. Identical native
// reasoning aliases, including a matching extracted block, count once. Distinct
// reasoning, visible text and tool arguments remain billable. The result is a
// local estimate, never a replacement for a nonzero authoritative receipt.
// Aggregate all billable fragments before estimation so per-field truncation
// cannot discard short choices, reasoning, or tool arguments.
func estimateOriginalCompletionTokens(choices []TextResponseChoice, modelName string) int {
	var billable strings.Builder
	for _, choice := range choices {
		message := choice.Message
		content := message.StringContent()
		billable.WriteString(content)
		billable.WriteString(string(message.Refusal))
		extracted, _ := ExtractThinkingContent(content)
		seen := map[string]struct{}{}
		if extracted != "" {
			seen[strings.TrimSpace(extracted)] = struct{}{}
		}
		for _, alias := range []*string{message.ReasoningContent, message.Reasoning, message.Thinking} {
			if alias == nil || *alias == "" {
				continue
			}
			key := strings.TrimSpace(*alias)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			billable.WriteString(*alias)
		}
		for _, call := range message.ToolCalls {
			billable.WriteString(call.CallText())
		}
	}
	return CountTokenText(billable.String(), modelName)
}
