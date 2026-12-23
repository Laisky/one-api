package controller

import (
	"math"
	"net/http"
	"slices"
	"sync"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// durationSpendGate is the controller-owned realtime.DurationBudget of one session that
// is billed by audio duration.
type durationSpendGate struct {
	mu sync.Mutex
	sessionReservation
	// funded are the last covered records, with durations rounded up to seconds.
	funded  []realtime.Record
	refusal error
}

// newDurationSpendGate prepares the budget of a session billed by audio duration.
//
// Parameters:
//   - c: the request, which supplies the logger and identity.
//   - m: the routed channel and the billed user and token.
//   - pricing: the settlement prices without usage.
//
// Returns:
//   - *durationSpendGate: the budget, or nil for a session that is billed by tokens. Its
//     admission hold covers realtimePreConsumeSeconds, and the caller debits it.
//   - *rmodel.ErrorWithStatusCode: a refusal when this channel cannot serve or price a
//     translation session; another channel may.
func newDurationSpendGate(c *gin.Context, m *meta.Meta, pricing quota.ComputeInput) (*durationSpendGate, *rmodel.ErrorWithStatusCode) {
	translation := m.Mode == relaymode.RealtimeTranslation
	native := m.APIType == apitype.OpenAI || m.APIType == apitype.Azure
	if translation && (!native || isGeminiLiveRequest(m)) {
		return nil, refuseRealtimeChannel(errors.New("the selected channel does not serve Realtime translation"))
	}
	if !native || isGeminiLiveRequest(m) {
		return nil, nil
	}
	g := &durationSpendGate{sessionReservation: newSessionReservation(c, m, pricing, 0)}
	if !g.PricesDuration(pricing.ModelName) {
		if translation {
			return nil, refuseRealtimeChannel(errors.Errorf(
				"model %q has no price per second on the selected channel; set audio.usd_per_second in its model_configs", pricing.ModelName))
		}
		return nil, nil
	}
	g.initial, _ = priceRealtimeRecords(g.pricing, pricing.GroupRatio, realtime.Record{Duration: true, Seconds: realtimePreConsumeSeconds})
	g.reserved = g.initial
	return g, nil
}

// refuseRealtimeChannel describes a refusal that another channel may not share.
// Parameters: cause is the client-facing reason. Returns: the 400 failure.
func refuseRealtimeChannel(cause error) *rmodel.ErrorWithStatusCode {
	return openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(cause), "channel_not_supported", http.StatusBadRequest)
}

// PricesDuration reports whether model has a positive price per second. Parameters:
// model is the session model or a transcription model it wants to use.
func (g *durationSpendGate) PricesDuration(model string) bool {
	cost, unpriced := priceRealtimeRecords(g.pricing, 1, realtime.Record{Model: model, Duration: true, Seconds: 3600})
	return cost > 0 && !unpriced
}

// EnsureRecords keeps the reservation at or above the price of the whole session so far.
// Durations are rounded up to a second, so a session is priced and extended at most once
// per second of audio. Parameters: records describe the session. Returns: nil when
// funded, or an error wrapping realtime.ErrBudgetExhausted or, for audio without a
// price, realtime.ErrUnpriceableInput; every later call then fails as well.
func (g *durationSpendGate) EnsureRecords(records []realtime.Record) error {
	rounded := slices.Clone(records)
	for i := range rounded {
		rounded[i].Seconds = math.Ceil(rounded[i].Seconds)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refusal != nil {
		return errors.WithStack(g.refusal)
	}
	if slices.EqualFunc(rounded, g.funded, func(a, b realtime.Record) bool { return a.Model == b.Model && a.Seconds == b.Seconds }) {
		return nil
	}
	need, unpriced := priceRealtimeRecords(g.pricing, g.pricing.GroupRatio, rounded...)
	if unpriced && g.pricing.GroupRatio != 0 {
		g.refusal = realtime.ErrUnpriceableInput
		return errors.Wrap(g.refusal, "price realtime audio")
	}
	if shortfall := need - g.reserved; shortfall > 0 {
		if err := g.extend(shortfall); err != nil {
			g.refusal = realtime.ErrBudgetExhausted
			g.lg.Warn("realtime session budget exhausted", zap.String("error", err.Error()),
				zap.Int64("reserved_quota", g.reserved), zap.Int64("required_quota", need))
			return errors.Wrap(g.refusal, "fund realtime audio")
		}
	}
	g.funded = rounded
	return nil
}

// settlement returns the funding state for the final ledger. The ledger already holds
// every second without a receipt as an estimate, so no other floor applies. It takes no
// parameters.
func (g *durationSpendGate) settlement() realtimeReservation {
	g.mu.Lock()
	defer g.mu.Unlock()
	return realtimeReservation{Reserved: g.reserved, Metadata: g.metadata(g.unfunded > 0)}
}
