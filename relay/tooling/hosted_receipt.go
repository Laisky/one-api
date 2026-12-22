package tooling

import (
	"context"

	"github.com/Laisky/errors/v2"
)

// Labels of charges that are upper bounds rather than reported amounts.
const (
	// EstimateContainerSession marks a container charged as a full session,
	// because the provider never reports how long it ran.
	EstimateContainerSession = "container_full_session"
	// EstimateContainerSize marks a container charged as the largest one,
	// because its memory size is unknown.
	EstimateContainerSize = "container_size_unknown"
	// EstimateImageTokens marks images priced from their size and quality,
	// because the response carried no image token usage.
	EstimateImageTokens = "image_tokens_missing"
)

// HostedToolReceipt is the billable provider-hosted tool work of one or more
// responses. The zero value is an empty receipt.
type HostedToolReceipt struct {
	// Calls counts tool calls by canonical name.
	Calls map[string]int64
	// Sessions counts container sessions by ContainerToolName. Providers that
	// price containers by call are charged from Calls instead.
	Sessions map[string]int64
	// Images lists the image generation work.
	Images []HostedImageUse
	// Estimates lists, by price name, why a charge is an upper bound.
	Estimates map[string]string
	// SearchesReported means the provider stated its billable searches, so a
	// count derived from output items must not replace them.
	SearchesReported bool
}

// Empty reports whether the receipt holds no billable work.
func (r HostedToolReceipt) Empty() bool {
	return len(r.Calls) == 0 && len(r.Sessions) == 0 && len(r.Images) == 0
}

// addCall counts n calls of a tool. Parameters: name is the canonical name.
func (r *HostedToolReceipt) addCall(name string, n int64) {
	if n <= 0 {
		return
	}
	if r.Calls == nil {
		r.Calls = make(map[string]int64)
	}
	r.Calls[name] = saturatingAdd(r.Calls[name], n)
}

// addSession counts container sessions. Parameters: name is the
// ContainerToolName, n the sessions, and reason labels the upper bound.
func (r *HostedToolReceipt) addSession(name string, n int64, reason string) {
	if r.Sessions == nil {
		r.Sessions = make(map[string]int64)
	}
	r.Sessions[name] = saturatingAdd(r.Sessions[name], n)
	r.estimate(name, reason)
}

// estimate labels the charge of name as an upper bound. The label of an unknown
// size is kept over the general session label.
func (r *HostedToolReceipt) estimate(name, reason string) {
	if r.Estimates == nil {
		r.Estimates = make(map[string]string)
	}
	if r.Estimates[name] != EstimateContainerSize {
		r.Estimates[name] = reason
	}
}

// Merge adds the work of other to r. Parameters: other is left unchanged.
func (r *HostedToolReceipt) Merge(other HostedToolReceipt) {
	for name, n := range other.Calls {
		r.addCall(name, n)
	}
	for name, n := range other.Sessions {
		r.addSession(name, n, other.Estimates[name])
	}
	r.Images = append(r.Images, other.Images...)
	r.SearchesReported = r.SearchesReported || other.SearchesReported
	for name, reason := range other.Estimates {
		r.estimate(name, reason)
	}
}

// PriceHostedToolReceipt prices observed hosted tool work. It extends
// PriceHostedToolCalls with container sizes and image tokens. Parameters: ctx
// carries request correlation, source identifies the channel and provider,
// modelName is the provider's model, receipt is the work, and groupRatio
// multiplies the price. Returns: the quota, its split by price name, and an error
// naming every executed tool without a price; the quota always covers the others.
func PriceHostedToolReceipt(ctx context.Context, source HostedToolPolicy, modelName string, receipt HostedToolReceipt, groupRatio float64) (int64, map[string]int64, error) {
	if receipt.Empty() {
		return 0, map[string]int64{}, nil
	}
	return source.resolve(ctx, modelName).priceReceipt(ctx, source, modelName, receipt, groupRatio)
}

// priceReceipt implements PriceHostedToolReceipt on a resolved policy. Parameters
// and returns are those of PriceHostedToolReceipt.
func (p toolPolicy) priceReceipt(ctx context.Context, source HostedToolPolicy, modelName string, receipt HostedToolReceipt, groupRatio float64) (int64, map[string]int64, error) {
	units := p.receiptUnits(receipt)
	total, detail, err := p.priceCalls(modelName, units, groupRatio)
	if !p.imageTokens || groupRatio < 0 {
		return total, detail, errors.WithStack(err)
	}
	var images float64
	for _, use := range receipt.Images {
		images += source.imageQuota(ctx, use)
	}
	if cost := quotaCeil(images * groupRatio); cost > 0 {
		detail[BuiltinImageGeneration] = saturatingAdd(detail[BuiltinImageGeneration], cost)
		total = saturatingAdd(total, cost)
	}
	return total, detail, errors.WithStack(err)
}

// receiptUnits converts a receipt to the units this policy prices per call.
// Parameters: receipt is the observed work. Returns: units by price name; images
// are included only when a per-image price replaces their token price.
func (p toolPolicy) receiptUnits(receipt HostedToolReceipt) map[string]int64 {
	units := make(map[string]int64, len(receipt.Calls)+len(receipt.Sessions))
	for name, n := range receipt.Calls {
		if p.containerSessions && (name == BuiltinCodeInterpreter || name == BuiltinShell) {
			continue
		}
		units[name] = n
	}
	if p.containerSessions {
		for name, n := range receipt.Sessions {
			units[name] = n
		}
	}
	if !p.imageTokens {
		for _, use := range receipt.Images {
			units[BuiltinImageGeneration] = saturatingAdd(units[BuiltinImageGeneration], max(use.Images, 1))
		}
	}
	return units
}

// estimateOf returns why the charge of a tool is an upper bound. Parameters: receipt is
// the observed work and name a price name. Returns: the label, empty for an exact
// charge, as that of a container on a provider that charges the counted calls.
func (p toolPolicy) estimateOf(receipt HostedToolReceipt, name string) string {
	reason := receipt.Estimates[name]
	if !p.containerSessions && (reason == EstimateContainerSession || reason == EstimateContainerSize) {
		return ""
	}
	return reason
}
