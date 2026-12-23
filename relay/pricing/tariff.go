package pricing

import (
	"math"
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// AudioRatioOverride reports whether a channel scalar ratio prices the audio
// relay's input unit (quota per character, byte or token-converted second)
// instead of the resolved audio tariff: the channel entry sets a ratio and no
// audio block, and the ratio is the operator's. A copy of the catalogue's own
// ratio is not: beside a duration price that number only serves token receipts,
// so as a price of seconds it would be far too cheap. Parameters: modelName is
// the mapped model, channelConfigs the channel model_configs and provider the
// pricing adaptor, which may be nil. Returns: true for the legacy scalar contract.
func AudioRatioOverride(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) bool {
	modelName = entryName(modelName, channelConfigs, provider)
	local, ok := channelConfigs[modelName]
	if !ok || local.Ratio == 0 || local.Audio != nil {
		return false
	}
	if len(local.TimeWindows) > 0 {
		return true
	}
	catalogue, known := resolveModelConfig(modelName, nil, provider, time.Time{}, withoutTimeWindow)
	return !known || math.Abs(local.Ratio-catalogue.Ratio) > catalogue.Ratio*1e-9
}
