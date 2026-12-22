package model

import (
	"math"
	"strings"

	"github.com/Laisky/errors/v2"
)

// UsageReceipt is one part of a request's provider work that is priced on its
// own: the token buckets that ran on one model, at one inference speed and in
// one location. PromptTokens never includes the cache buckets.
type UsageReceipt struct {
	// Model is the provider model that did the work. It is empty for work on
	// the model the request is billed as.
	Model                                  string
	PromptTokens, CompletionTokens         int
	CachedTokens                           int
	CacheWrite5mTokens, CacheWrite1hTokens int
	// CacheWrite12hTokens counts writes with OpenAI's 12-hour lifetime.
	CacheWrite12hTokens int
	Speed, InferenceGeo string
	// ServiceTier is the processing tier that prices this part. It is empty when
	// the request's own tier applies, and for a provider whose reported tier is a
	// capacity commitment that does not change prices.
	ServiceTier string
	// ServiceTierUnverified marks a ServiceTier that the provider's receipt could
	// not confirm (see Usage.ServiceTierUnverified).
	ServiceTierUnverified bool
	// SpeedAssumed marks a Speed the provider did not report for this part. It
	// raises the price only on a model whose tariff lists that speed.
	SpeedAssumed bool
	// Answering states which other models can have done this part (see
	// Usage.Answering), nil when Model or the billed model did it.
	Answering *AnsweringModels
	// Request, when set, is the complete usage of one provider request whose price can
	// depend on its input length. The part then costs what that request alone would, is
	// never summed with another part, and leaves the other fields empty. Treat it as
	// immutable.
	Request *Usage
}

// SameTariff reports whether r and other are priced identically, so their
// tokens may be summed. Parameters: other is the receipt to compare.
func (r UsageReceipt) SameTariff(other UsageReceipt) bool {
	return r.Request == nil && other.Request == nil && r.Answering == other.Answering &&
		r.Model == other.Model && r.SpeedAssumed == other.SpeedAssumed &&
		normalizedReceiptTier(r.ServiceTier) == normalizedReceiptTier(other.ServiceTier) &&
		r.ServiceTierUnverified == other.ServiceTierUnverified &&
		normalizedProcessing(r.Speed) == normalizedProcessing(other.Speed) &&
		normalizedProcessing(r.InferenceGeo) == normalizedProcessing(other.InferenceGeo)
}

// Empty reports whether r carries no billable tokens.
func (r UsageReceipt) Empty() bool {
	return r.Request == nil && r.PromptTokens == 0 && r.CompletionTokens == 0 && r.CachedTokens == 0 &&
		r.CacheWrite5mTokens == 0 && r.CacheWrite1hTokens == 0 && r.CacheWrite12hTokens == 0
}

// Usage returns r as a standalone usage snapshot for the quota calculation. It
// takes no parameters; the token counters of the result are a copy.
func (r UsageReceipt) Usage() *Usage {
	if r.Request != nil {
		usage := *r.Request
		if usage.PromptTokensDetails != nil {
			details := *usage.PromptTokensDetails
			usage.PromptTokensDetails = &details
		}
		return &usage
	}
	usage := &Usage{PromptCache: PromptCacheExcluded, PromptTokens: r.PromptTokens, CompletionTokens: r.CompletionTokens,
		TotalTokens: r.PromptTokens + r.CompletionTokens, CacheWrite5mTokens: r.CacheWrite5mTokens,
		CacheWrite1hTokens: r.CacheWrite1hTokens, CacheWrite12hTokens: r.CacheWrite12hTokens, Speed: r.Speed, InferenceGeo: r.InferenceGeo,
		ServiceTier: r.ServiceTier, ServiceTierUnverified: r.ServiceTierUnverified, Answering: r.Answering}
	if r.CachedTokens > 0 {
		usage.PromptTokensDetails = &UsagePromptTokensDetails{CachedTokens: r.CachedTokens}
	}
	return usage
}

// normalizedProcessing maps a reported speed or location to its price identity:
// absence and the standard or global value are the same unmodified tariff.
func normalizedProcessing(value string) string {
	switch value = strings.ToLower(strings.TrimSpace(value)); value {
	case "standard", "global", "not_available":
		return ""
	default:
		return value
	}
}

// normalizedReceiptTier maps a processing tier to its price identity. An absent
// tier stays distinct from the standard one, because the request's own tier then
// applies. Parameters: tier is the raw value.
func normalizedReceiptTier(tier string) string {
	switch tier = strings.ToLower(strings.TrimSpace(tier)); tier {
	case "fast":
		return "priority"
	case "standard", "standard_only":
		return "default"
	default:
		return tier
	}
}

// CostlierProcessing merges a later cumulative report of one speed or location.
// Parameters: reported is the value known so far and update the new one, nil when
// absent. Returns: the update, except that a value with its own price is never
// replaced by the standard tariff, because the reported work already ran.
func CostlierProcessing(reported string, update *string) string {
	if update == nil || (normalizedProcessing(*update) == "" && normalizedProcessing(reported) != "") {
		return reported
	}
	return *update
}

// AppendUsageReceipt adds receipt to receipts, summing it into an entry with the
// same tariff. Parameters: receipts is owned by the caller and receipt holds
// nonnegative counts. Returns: the extended list, or an error when a sum is
// negative or unrepresentable; an empty receipt is not added.
func AppendUsageReceipt(receipts []UsageReceipt, receipt UsageReceipt) ([]UsageReceipt, error) {
	if receipt.Empty() {
		return receipts, nil
	}
	if receipt.Request != nil {
		return append(receipts, receipt), nil
	}
	index := len(receipts)
	for i, existing := range receipts {
		if existing.SameTariff(receipt) {
			index = i
			break
		}
	}
	if index == len(receipts) {
		receipts = append(receipts, UsageReceipt{Model: receipt.Model, Speed: receipt.Speed, InferenceGeo: receipt.InferenceGeo,
			SpeedAssumed: receipt.SpeedAssumed, ServiceTier: receipt.ServiceTier, ServiceTierUnverified: receipt.ServiceTierUnverified, Answering: receipt.Answering})
	}
	target := receipts[index]
	total := 0
	for _, pair := range []struct {
		target *int
		value  int
	}{
		{&target.PromptTokens, receipt.PromptTokens}, {&target.CompletionTokens, receipt.CompletionTokens},
		{&target.CachedTokens, receipt.CachedTokens}, {&target.CacheWrite5mTokens, receipt.CacheWrite5mTokens},
		{&target.CacheWrite1hTokens, receipt.CacheWrite1hTokens}, {&target.CacheWrite12hTokens, receipt.CacheWrite12hTokens},
	} {
		if pair.value < 0 || pair.value > math.MaxInt-*pair.target || pair.value+*pair.target > math.MaxInt-total {
			return nil, errors.New("usage receipt token total overflows")
		}
		*pair.target += pair.value
		total += *pair.target
	}
	receipts[index] = target
	return receipts, nil
}

// UsageReceipts returns the priced parts of u. A usage without separate parts is
// one receipt on the billed model at u's speed and location. It takes no
// parameters; the result is a copy.
func (u *Usage) UsageReceipts() []UsageReceipt {
	if u == nil {
		return nil
	}
	if len(u.SettlementReceipts) > 0 {
		return append([]UsageReceipt(nil), u.SettlementReceipts...)
	}
	receipt := UsageReceipt{PromptTokens: max(u.PromptTokens, 0), CompletionTokens: max(u.CompletionTokens, 0),
		CacheWrite5mTokens: max(u.CacheWrite5mTokens, 0), CacheWrite1hTokens: max(u.CacheWrite1hTokens, 0),
		CacheWrite12hTokens: max(u.CacheWrite12hTokens, 0), Speed: u.Speed, InferenceGeo: u.InferenceGeo, Answering: u.Answering}
	if u.PromptCache != PromptCacheExcluded {
		// Anthropic's service_tier is a capacity commitment without its own price.
		receipt.ServiceTier, receipt.ServiceTierUnverified = u.ServiceTier, u.ServiceTierUnverified
	}
	if u.PromptTokensDetails != nil {
		receipt.CachedTokens = max(u.PromptTokensDetails.CachedTokens, 0)
	}
	if u.PromptCache == PromptCacheIncluded {
		receipt.PromptTokens = max(receipt.PromptTokens-receipt.CachedTokens-receipt.CacheWrite5mTokens-receipt.CacheWrite1hTokens-receipt.CacheWrite12hTokens, 0)
	}
	if receipt.Empty() {
		return nil
	}
	return []UsageReceipt{receipt}
}

// RequestReceipt returns u as one part that costs what the same provider request alone
// would (see UsageReceipt.Request). It leaves out the tool cost, which is settled once for
// all requests of a tool loop. It takes no parameters. Returns: the part, whose token
// counters are a copy, and false when u reports no tokens.
func (u *Usage) RequestReceipt() (UsageReceipt, bool) {
	if len(u.UsageReceipts()) == 0 {
		return UsageReceipt{}, false
	}
	request := UsageReceipt{Request: u}.Usage()
	request.ToolsCost = 0
	return UsageReceipt{Request: request}, true
}

// MergeUsageReceipts combines the priced parts of two rounds of one request, so
// rounds that ran at different speeds, in different locations or on different
// models keep their own prices. Parameters: left and right are the rounds' usage
// snapshots, which are not modified. Returns: the speed and location every token
// shares, or the separate receipts when they differ or carry a processing tier,
// which no other result reports, and an error when a sum is unrepresentable.
func MergeUsageReceipts(left, right *Usage) (speed, inferenceGeo string, receipts []UsageReceipt, err error) {
	for _, receipt := range append(left.UsageReceipts(), right.UsageReceipts()...) {
		if receipts, err = AppendUsageReceipt(receipts, receipt); err != nil {
			return "", "", nil, err
		}
	}
	switch {
	case len(receipts) == 0:
		// Neither round reported tokens; keep whatever processing is known.
		for _, usage := range []*Usage{left, right} {
			if usage == nil {
				continue
			}
			if normalizedProcessing(speed) == "" && usage.Speed != "" {
				speed = usage.Speed
			}
			if normalizedProcessing(inferenceGeo) == "" && usage.InferenceGeo != "" {
				inferenceGeo = usage.InferenceGeo
			}
		}
		return speed, inferenceGeo, nil, nil
	case len(receipts) == 1 && receipts[0].Request == nil && receipts[0].Answering == nil && receipts[0].Model == "" && !receipts[0].SpeedAssumed && receipts[0].ServiceTier == "" && !receipts[0].ServiceTierUnverified:
		return receipts[0].Speed, receipts[0].InferenceGeo, nil, nil
	default:
		return "", "", receipts, nil
	}
}

// SameProviderModel reports whether two provider model names identify the same
// tariff: case, a release-date suffix ("-20251101" or "@20251101") and a
// "-latest" suffix do not matter. Parameters: left and right are model names.
func SameProviderModel(left, right string) bool {
	return UndatedModelName(left) == UndatedModelName(right)
}

// UndatedModelName returns the lower-case provider model name without its
// release-date or "-latest" suffix. Parameters: name is the model name.
func UndatedModelName(name string) string {
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), "-latest")
	const dateLength = 8
	if cut := len(name) - dateLength - 1; cut > 0 && (name[cut] == '-' || name[cut] == '@') &&
		strings.Trim(name[cut+1:], "0123456789") == "" {
		name = name[:cut]
	}
	return name
}
