package controller

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// A provider bills reasoning tokens that the answer does not show. When its usage
// is lost, only the shown part can be counted. The charge then also covers the most
// reasoning that can plausibly be missing; docs/manuals/billing.md explains the rule.

const (
	// defaultOutputTokensPerSecond bounds how fast a model reasons. It is twice the
	// fastest speed OpenAI targets for its priority tier (100 tokens per second).
	// https://openai.com/api-priority-processing/
	defaultOutputTokensPerSecond = 200
	// groqOutputTokensPerSecond and cerebrasOutputTokensPerSecond are the highest
	// speeds these providers publish. https://console.groq.com/docs/models
	// https://inference-docs.cerebras.ai/models/overview
	groqOutputTokensPerSecond     = 1000
	cerebrasOutputTokensPerSecond = 3000

	// outputAdmissionKey holds the outputAdmission of the current attempt.
	outputAdmissionKey = "output_admission"
	// hiddenOutputMetadataKey records the estimated hidden tokens of a charge.
	hiddenOutputMetadataKey = "estimated_hidden_output_tokens"
	// lostUsageReason labels a charge whose usage was missing entirely.
	lostUsageReason = "missing_or_zero_usage_retained_reservation"
)

// reasoningDisplay says how a channel shows the reasoning of its models.
type reasoningDisplay uint8

const (
	// reasoningMayHide is a channel that can answer without showing that it reasoned.
	reasoningMayHide reasoningDisplay = iota
	// reasoningSummarized is a channel whose visible reasoning is a summary.
	reasoningSummarized
	// reasoningRaw is a channel that streams the billed reasoning text itself.
	reasoningRaw
)

// reasoningDisplays lists the documented display of each provider. Unlisted
// channels may hide reasoning.
var reasoningDisplays = map[int]reasoningDisplay{
	channeltype.OpenAI: reasoningSummarized, channeltype.Azure: reasoningSummarized,
	channeltype.XAI: reasoningSummarized, channeltype.OpenRouter: reasoningSummarized,
	channeltype.Gemini: reasoningSummarized, channeltype.GeminiOpenAICompatible: reasoningSummarized,
	channeltype.VertextAI: reasoningSummarized, channeltype.Anthropic: reasoningSummarized,
	channeltype.AwsClaude: reasoningSummarized, channeltype.Doubao: reasoningSummarized,

	channeltype.DeepSeek: reasoningRaw, channeltype.Moonshot: reasoningRaw,
	channeltype.Zhipu: reasoningRaw, channeltype.Zai: reasoningRaw,
	channeltype.Ali: reasoningRaw, channeltype.AliBailian: reasoningRaw,
	channeltype.Minimax: reasoningRaw, channeltype.SiliconFlow: reasoningRaw,
	channeltype.StepFun: reasoningRaw, channeltype.BaiduV2: reasoningRaw,
}

// outputTokenRate returns the output speed that bounds unseen reasoning.
// Parameters: channelType is the provider's channel type. Returns: tokens per second.
func outputTokenRate(channelType int) int {
	switch channelType {
	case channeltype.Groq:
		return groqOutputTokensPerSecond
	case channeltype.Cerebras:
		return cerebrasOutputTokensPerSecond
	default:
		return defaultOutputTokensPerSecond
	}
}

// outputAdmission is what settlement needs to estimate an unmeasured output.
type outputAdmission struct {
	// payload is the dispatched request, as JSON or as a value that encodes to it.
	payload any
	// capped reports that the client set an output limit, which the reservation holds.
	capped bool
	// requote prices the reservation for a given output. It is set only when the
	// request had no output limit and the reservation assumed the model's maximum.
	requote func(output int) int64
	// roundsHidden is the hidden output that was already added to the rounds of a
	// gateway tool loop.
	roundsHidden int
}

// recordOutputAdmission stores the admission of the current attempt and replaces
// the one of an earlier attempt. Parameters: c is the request and admission may be
// nil for a request without generated text.
func recordOutputAdmission(c *gin.Context, admission *outputAdmission) {
	c.Set(outputAdmissionKey, admission)
}

// countRoundHiddenOutput records the hidden output added to one round of a gateway tool
// loop, so the consume log of the request states it. Parameters: c is the request and
// tokens the addition.
func countRoundHiddenOutput(c *gin.Context, tokens int) {
	raw, _ := c.Get(outputAdmissionKey)
	if recorded, _ := raw.(*outputAdmission); recorded != nil {
		recorded.roundsHidden += tokens
	}
}

// outputAdmissionFrom returns the admission of the current attempt with the
// payload that was finally dispatched. Parameters: c is the request. Returns: nil
// when no text generation was admitted.
func outputAdmissionFrom(c *gin.Context) *outputAdmission {
	raw, _ := c.Get(outputAdmissionKey)
	recorded, _ := raw.(*outputAdmission)
	if recorded == nil {
		return nil
	}
	admission := *recorded
	if _, exact := admission.payload.(json.RawMessage); !exact {
		admission.payload = tierAdmissionPreparedPayload(c, admission.payload)
	}
	return &admission
}

// outputControls are the request members that bound or disable generation.
type outputControls struct {
	// limit is the output limit of one choice, 0 for none.
	limit int
	// choices is the number of answers, at least 1.
	choices int
	// asked and off report a request that turns reasoning on or off.
	asked, off bool
}

// readOutputControls reads the controls of a dispatched request in the wire format
// of any supported provider. Parameters: payload is raw JSON or a request value.
// Returns: the controls; an unreadable payload has none.
func readOutputControls(payload any) outputControls {
	controls := outputControls{choices: 1}
	raw, ok := payload.(json.RawMessage)
	if !ok {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return controls
		}
		raw = encoded
	}
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return controls
	}
	controls.read(root, false)
	controls.off = controls.off && !controls.asked
	return controls
}

// read collects the controls of one JSON object and of the nested objects that
// providers use for them. Parameters: node is the object and reasoning reports that
// it only configures reasoning.
func (o *outputControls) read(node map[string]any, reasoning bool) {
	for key, value := range node {
		switch strings.ReplaceAll(strings.ToLower(key), "_", "") {
		case "maxtokens", "maxcompletiontokens", "maxoutputtokens":
			// reasoning.max_tokens is a thinking budget.
			if count := jsonCount(value); !reasoning {
				o.limit = max(o.limit, count)
			}
		case "n", "candidatecount":
			o.choices = max(o.choices, jsonCount(value))
		case "reasoningeffort", "effort", "thinkinglevel":
			if effort, ok := value.(string); ok && effort != "" {
				o.decide(!strings.EqualFold(effort, "none"))
			}
		case "enablethinking":
			if enabled, ok := value.(bool); ok {
				o.decide(enabled)
			}
		case "enabled":
			if enabled, ok := value.(bool); ok && reasoning {
				o.decide(enabled)
			}
		case "thinkingbudget", "budgettokens":
			if budget, ok := value.(float64); ok {
				o.decide(budget != 0)
			}
		case "type":
			if kind, ok := value.(string); ok && reasoning {
				o.decide(!strings.EqualFold(kind, "disabled"))
			}
		case "reasoning", "thinking", "thinkingconfig":
			if nested, ok := value.(map[string]any); ok {
				o.read(nested, true)
			}
		case "generationconfig", "outputconfig", "chattemplatekwargs", "parameters", "input":
			if nested, ok := value.(map[string]any); ok {
				o.read(nested, false)
			}
		}
	}
}

// decide records a control that turns reasoning on or off. Parameters: on is its state.
func (o *outputControls) decide(on bool) {
	o.asked, o.off = o.asked || on, o.off || !on
}

// jsonCount returns a positive JSON number as an int, 0 for anything else.
// Parameters: value is a decoded JSON value.
func jsonCount(value any) int {
	number, ok := value.(float64)
	if !ok || number < 1 || number > math.MaxInt32 {
		return 0
	}
	return int(number)
}

// unseenOutput estimates the billed output that an answer does not show.
type unseenOutput struct {
	controls outputControls
	// capped reports that the reservation holds the client's output limit.
	capped bool
	// reasons reports that the model can reason on this request.
	reasons bool
	display reasoningDisplay
	// ceiling is the most output the request allows, 0 when unknown.
	ceiling int
	// rate is the fastest plausible output speed in tokens per second.
	rate int
}

// newUnseenOutput describes the output a request allows. Parameters: meta is the
// attempt, modelName the priced model, configs the channel model configs, provider
// the pricing adaptor and controls the dispatched controls.
func newUnseenOutput(meta *metalib.Meta, modelName string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, controls outputControls) unseenOutput {
	out := unseenOutput{controls: controls, display: reasoningDisplays[meta.ChannelType], rate: outputTokenRate(meta.ChannelType)}
	published, _ := pricing.ResolveModelMetadata(modelName, provider, meta.StartTime)
	capable := len(published.SupportedReasoningEfforts) > 0 || slices.Contains(published.SupportedFeatures, "reasoning")
	out.reasons = controls.asked || (capable && !controls.off && published.DefaultReasoningEffort != "none")
	maximum, _ := pricing.ModelOutputLimits(modelName, configs, provider, meta.StartTime)
	out.ceiling = controls.limit
	// xAI: max_completion_tokens "does not apply to tokens used for reasoning".
	// https://docs.grok.com/developers/rest-api-reference/inference/chat-completions.md
	if out.ceiling == 0 || (meta.ChannelType == channeltype.XAI && out.reasons) {
		out.ceiling = maximum
	}
	return out
}

// widen makes the estimate cover another model that may have answered the request.
// Parameters: other describes the same request on that model.
func (u *unseenOutput) widen(other unseenOutput) {
	u.reasons = u.reasons || other.reasons
	if u.ceiling == 0 || other.ceiling == 0 {
		u.ceiling = 0 // one of the limits is unknown
		return
	}
	u.ceiling = max(u.ceiling, other.ceiling)
}

// allowance returns the most output that can be missing from a count of visible
// tokens: what the model can generate in the elapsed time, but not less than the
// output the gateway reserves by default, because a provider may continue after the
// connection broke. Parameters: visible is the count and elapsed the time since the
// request started. Returns: the tokens to add, within the ceiling.
func (u unseenOutput) allowance(visible int, elapsed time.Duration) int {
	tokens := max(float64(config.DefaultMaxToken), elapsed.Seconds()*float64(u.rate)) * float64(u.controls.choices)
	if u.ceiling > 0 {
		tokens = min(tokens, float64(u.ceiling)*float64(u.controls.choices)-float64(visible))
	}
	return int(min(max(tokens, 0), math.MaxInt32))
}

// reserved reports that the reservation already covers every token the provider can
// have generated: it holds the client's output limit, and the model does not reason.
func (u unseenOutput) reserved() bool {
	return !u.reasons && u.capped
}

// hidden returns the output to add to an unreported output count: reasoning that the
// answer does not show, or, when nothing arrived, the whole answer of any model.
// Parameters: visible is the count, estimate says what it covers and elapsed is the
// time since the request started. Returns: 0 when the count covers all output or the
// reservation covers the rest.
func (u unseenOutput) hidden(visible int, estimate relaymodel.OutputEstimate, elapsed time.Duration) int {
	shown := u.display == reasoningRaw ||
		(estimate == relaymodel.OutputWithReasoning && u.display != reasoningSummarized)
	if estimate == relaymodel.OutputReported || u.reserved() || (visible > 0 && (!u.reasons || shown)) {
		return 0
	}
	return u.allowance(visible, elapsed)
}

// unmeasuredSettlement is the outcome of settleUnmeasuredOutput.
type unmeasuredSettlement struct {
	// usage is the usage to price; nil stays nil when nothing can be estimated.
	usage *relaymodel.Usage
	// floor is the least charge while the usage is an estimate.
	floor int64
	// hidden is the number of output tokens that were added, and earlier the number
	// that the rounds of a tool loop had before.
	hidden, earlier int
	// requoted reports that floor was lowered to the plausible output.
	requoted bool
}

// retain restores the whole reservation as the least charge when the price of the
// usage is not certain either: the provider reported a processing tier that the
// request did not ask for, or a unit without a tariff. A tier that the provider did
// not confirm is priced as requested, because it can only run at that tier or a
// cheaper one. Parameters: usage is the settled usage, meta the attempt, result the
// computed price and reservation the quota held.
func (s *unmeasuredSettlement) retain(usage *relaymodel.Usage, meta *metalib.Meta, result quotautil.ComputeResult, reservation int64) {
	tier := adaptor.CanonicalServiceTier(usage.ServiceTier)
	expected := tier == adaptor.ServiceTierStandard || tier == adaptor.CanonicalServiceTier(meta.ServiceTier)
	if !s.requoted || !expected || len(result.BillingIssues) > 0 {
		s.floor = reservation
	}
}

// settleUnmeasuredOutput prepares a usage whose output the provider did not report
// for settlement. It adds the reasoning that the answer cannot show and lowers a
// reservation that assumed the model's maximum output to the most that is
// plausible. Measured usage is returned unchanged. Parameters: ctx carries the
// admission, meta is the attempt, modelName the priced model, configs the channel
// model configs, usage the observed usage (may be nil or empty) and reservation the
// quota held. Returns: the usage and the least charge of an estimate.
func settleUnmeasuredOutput(ctx context.Context, meta *metalib.Meta, modelName string, configs map[string]model.ModelConfigLocal, usage *relaymodel.Usage, reservation int64) unmeasuredSettlement {
	settled := unmeasuredSettlement{usage: usage, floor: estimatedSettlementFloor(ctx, reservation)}
	lost := usage == nil || (!hasBillableUsage(usage) && usage.BillingEstimateReason == "")
	admission := billingIdentityFromContext(ctx).output
	if admission == nil || hasSettlementFloor(ctx) || (!lost && usage.BillingEstimateReason == "") {
		return settled
	}
	provider, controls := resolvePricingAdaptor(meta), readOutputControls(admission.payload)
	out := newUnseenOutput(meta, modelName, configs, provider, controls)
	if meta.ModelChoice != nil {
		for _, other := range meta.ModelChoice.Priced {
			out.widen(newUnseenOutput(meta, other, configs, provider, controls))
		}
	}
	out.capped = admission.capped
	settled.earlier = admission.roundsHidden
	elapsed := time.Duration(0)
	if !meta.StartTime.IsZero() {
		elapsed = max(time.Since(meta.StartTime), 0)
	}
	output := 0
	if lost && out.reserved() {
		return settled
	}
	if lost {
		output = out.allowance(0, elapsed)
		settled.hidden = output
		settled.usage = &relaymodel.Usage{PromptTokens: meta.PromptTokens, CompletionTokens: output,
			TotalTokens: meta.PromptTokens + output, BillingEstimateReason: lostUsageReason}
	} else {
		settled.hidden = out.hidden(usage.CompletionTokens, usage.OutputEstimate, elapsed)
		usage.CompletionTokens += settled.hidden
		usage.TotalTokens += settled.hidden
		usage.OutputEstimate = relaymodel.OutputReported
		output = usage.CompletionTokens
		if !hasBillableUsage(usage) {
			// A labeled receipt without any count says nothing about the output.
			output = out.allowance(0, elapsed)
		}
	}
	if admission.requote != nil {
		if quote := admission.requote(max(output, 1)); quote >= 0 {
			settled.floor, settled.requoted = min(settled.floor, quote), true
			if usage != nil {
				// The stream meter records the same quote.
				usage.BillingEstimateQuotaFloor = min(usage.BillingEstimateQuotaFloor, settled.floor)
			}
		}
	}
	gmw.GetLogger(ctx).Debug("settle an unmeasured output at its highest plausible amount",
		zap.String("model", modelName), zap.Bool("usage_lost", lost), zap.Bool("model_reasons", out.reasons),
		zap.Int("output_tokens", output), zap.Int("hidden_output_tokens", settled.hidden),
		zap.Duration("elapsed", elapsed), zap.Int64("reservation", reservation), zap.Int64("least_charge", settled.floor))
	return settled
}

// label records the added tokens in the consume log. Parameters: metadata is the log
// metadata (not mutated). Returns: metadata itself when nothing was added.
func (s unmeasuredSettlement) label(metadata model.LogMetadata) model.LogMetadata {
	if s.hidden+s.earlier <= 0 {
		return metadata
	}
	out := cloneLogMetadata(metadata)
	out[hiddenOutputMetadataKey] = s.hidden + s.earlier
	return out
}
