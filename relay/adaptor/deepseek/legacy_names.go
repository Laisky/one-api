package deepseek

import "slices"

// legacyFlashNames are two names of the V3 generation. DeepSeek announced their end for
// 2026-07-24 (https://api-docs.deepseek.com/updates/) and documents them no longer, but on
// 2026-12-22 its API still answered both as deepseek-flash: deepseek-chat without and
// deepseek-reasoner with thinking. They are therefore not offered to new channels, while a
// channel that still uses one pays the Flash price instead of the fallback for unknown models.
var legacyFlashNames = []string{"deepseek-chat", "deepseek-reasoner"}

// TariffModelName implements adaptor.TariffNamePolicy. Parameters: modelName is the name
// sent to DeepSeek. Returns: "deepseek-flash" for a legacy name, else modelName.
func (a *Adaptor) TariffModelName(modelName string) string {
	if slices.Contains(legacyFlashNames, modelName) {
		return "deepseek-flash"
	}
	return modelName
}
