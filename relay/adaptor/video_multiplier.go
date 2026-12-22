package adaptor

import (
	"math"
	"strconv"
	"strings"
)

const (
	// VideoResolutionUnknownReason labels a video charge whose stated resolution
	// the model's price table does not identify, billed at its highest multiplier.
	VideoResolutionUnknownReason = "video_resolution_not_in_price_table"
	// VideoDefaultResolutionUnknownReason labels a video charge for a request
	// without a resolution on a price table that does not document which
	// resolution costs the base rate, billed at its highest multiplier.
	VideoDefaultResolutionUnknownReason = "video_default_resolution_not_in_price_table"
)

// VideoMultiplier is the resolution price factor of one video request.
type VideoMultiplier struct {
	// Value multiplies the per-second price. It is always positive.
	Value float64
	// EstimateReason is empty for a factor the price table states. Otherwise the
	// factor is the table's highest and the charge must carry this reason.
	EstimateReason string
}

// ResolveMultiplier returns the price factor of a video at the stated
// resolutions, for the reservation and the settlement alike.
//
// A resolution matches the price table by its frame size in either orientation
// (1280x720, 720*1280) or by its nominal height (720p, and 4k for 2160p). One
// that the table does not identify costs the model's highest multiplier, never
// less than the base rate, and is an estimate. A request that states none renders
// at the provider's default, the table's base resolution. A model without
// multipliers has one price.
//
// Parameters: stated lists every resolution field of the request or receipt;
// blanks and aspect ratios such as 16:9 state no resolution, and the dearest of
// several wins because the relay does not know which one the provider reads.
// Returns: the factor and the reason when it is an estimate.
func (cfg *VideoPricingConfig) ResolveMultiplier(stated ...string) VideoMultiplier {
	table := cfg.resolutionTable()
	if len(table) == 0 {
		return VideoMultiplier{Value: 1}
	}
	var dearest VideoMultiplier
	for _, value := range stated {
		resolution := normalizeResolutionKey(value)
		if resolution == "" || isAspectRatio(resolution) {
			continue
		}
		multiplier := table.lookup(resolution)
		if multiplier.Value > dearest.Value || multiplier.Value == dearest.Value && multiplier.EstimateReason != "" {
			dearest = multiplier
		}
	}
	if dearest.Value > 0 {
		return dearest
	}
	if base := normalizeResolutionKey(cfg.BaseResolution); base != "" {
		return VideoMultiplier{Value: max(1, table[base])}
	}
	for _, multiplier := range table {
		if multiplier == 1 {
			return VideoMultiplier{Value: 1} // this entry documents the base rate
		}
	}
	return VideoMultiplier{Value: table.highest(), EstimateReason: VideoDefaultResolutionUnknownReason}
}

// EffectiveMultiplier returns the price factor of ResolveMultiplier for one
// resolution. A caller that writes a charge must use ResolveMultiplier, which
// also reports whether the factor is an estimate. Parameters: resolution is the
// stated resolution, or empty. Returns: the positive factor.
func (cfg *VideoPricingConfig) EffectiveMultiplier(resolution string) float64 {
	return cfg.ResolveMultiplier(resolution).Value
}

// videoResolutionTable maps normalized resolutions to positive price factors.
type videoResolutionTable map[string]float64

// resolutionTable returns the priced resolutions of cfg, with the base
// resolution at 1 unless the table prices it. It takes no parameters. Returns: an
// empty table when cfg charges every resolution alike.
func (cfg *VideoPricingConfig) resolutionTable() videoResolutionTable {
	if cfg == nil {
		return nil
	}
	table := make(videoResolutionTable, len(cfg.ResolutionMultipliers)+1)
	single := true
	for key, multiplier := range cfg.ResolutionMultipliers {
		if !(multiplier > 0) || math.IsInf(multiplier, 0) {
			continue
		}
		single = single && multiplier == 1
		resolution := normalizeResolutionKey(key)
		table[resolution] = max(table[resolution], multiplier)
	}
	if single {
		return nil
	}
	if base := normalizeResolutionKey(cfg.BaseResolution); base != "" && table[base] == 0 {
		table[base] = 1
	}
	return table
}

// lookup prices one stated resolution. Parameters: resolution is normalized and
// not empty. Returns: the table's factor for this frame size or nominal height, or
// the highest factor as an estimate when the table does not identify it.
func (t videoResolutionTable) lookup(resolution string) VideoMultiplier {
	if multiplier := t[resolution]; multiplier > 0 {
		return VideoMultiplier{Value: multiplier}
	}
	lowest, highest := math.Inf(1), 0.0
	for key, multiplier := range t {
		if sameNominalHeight(key, resolution) {
			lowest, highest = min(lowest, multiplier), max(highest, multiplier)
		}
	}
	switch {
	case highest == 0:
		return VideoMultiplier{Value: t.highest(), EstimateReason: VideoResolutionUnknownReason}
	case lowest != highest:
		// Several frame sizes of this height have different prices.
		return VideoMultiplier{Value: highest, EstimateReason: VideoResolutionUnknownReason}
	default:
		return VideoMultiplier{Value: highest}
	}
}

// highest returns the largest factor of the table, at least the base rate. It
// takes no parameters.
func (t videoResolutionTable) highest() float64 {
	highest := 1.0
	for _, multiplier := range t {
		highest = max(highest, multiplier)
	}
	return highest
}

// sameNominalHeight reports whether two normalized resolutions name the same
// video height, one or both of them as a label such as 720p. Two frame sizes never
// match here: a size the table does not list can cost more than one it lists.
// Parameters: a and b are normalized. Returns: true on a match.
func sameNominalHeight(a, b string) bool {
	aWidth, aHeight, aFrame := parseFrameSize(a)
	bWidth, bHeight, bFrame := parseFrameSize(b)
	if aFrame && bFrame {
		return false
	}
	if !aFrame {
		aHeight = nominalHeight(a)
	}
	if !bFrame {
		bHeight = nominalHeight(b)
	}
	if aFrame && !standardFrameShape(aWidth, aHeight) || bFrame && !standardFrameShape(bWidth, bHeight) {
		return false
	}
	return aHeight > 0 && aHeight == bHeight
}

// standardFrameShape reports whether a frame is no wider than cinema format
// (12:5); a wider one has more pixels than its nominal height suggests.
// Parameters: width and height are positive with width >= height.
func standardFrameShape(width, height int) bool { return width*5 <= height*12 }

// nominalHeight parses a resolution label. Parameters: label is normalized, such
// as 720p, 720 or 4k. Returns: the height in lines, or 0 for a label without an
// unambiguous one ("2k" and "hd" name different sizes at different providers).
func nominalHeight(label string) int {
	switch label {
	case "4k", "uhd":
		return 2160
	case "8k":
		return 4320
	case "fhd", "fullhd":
		return 1080
	}
	height, err := strconv.Atoi(strings.TrimSuffix(label, "p"))
	if err != nil || height < 100 || height > 10000 {
		return 0
	}
	return height
}

// normalizeResolutionKey returns the canonical spelling of a resolution: lower
// case without spaces, and a frame size as its longer side, "x" and its shorter
// side. Encoders store 1080p in 1088 lines, a multiple of their block size, so that
// frame is spelled as 1080. Parameters: value is the client's, provider's or
// operator's spelling. Returns: the canonical spelling, or empty for a blank value.
func normalizeResolutionKey(value string) string {
	compact := strings.Join(strings.Fields(strings.ToLower(value)), "")
	if width, height, ok := parseFrameSize(compact); ok {
		if height == 1088 {
			height = 1080
		}
		return strconv.Itoa(width) + "x" + strconv.Itoa(height)
	}
	return compact
}

// parseFrameSize parses "WIDTHxHEIGHT", also written with "*", "×" or, for sizes
// of at least 100 pixels, ":". Parameters: value has no spaces and is lower case.
// Returns: the longer and the shorter side, and whether value is a frame size.
func parseFrameSize(value string) (int, int, bool) {
	width, height, ok := parseSides(value, "x*×")
	if !ok {
		if width, height, ok = parseSides(value, ":"); !ok || height < 100 {
			return 0, 0, false
		}
	}
	return width, height, true
}

// isAspectRatio reports whether value is a shape such as 16:9, which states no
// resolution. Parameters: value is normalized.
func isAspectRatio(value string) bool {
	_, short, ok := parseSides(value, ":")
	return ok && short < 100
}

// parseSides splits value at one of separators into two positive integers.
// Parameters: value is the text and separators lists the accepted characters.
// Returns: the longer and the shorter side, and whether value has this form. A side
// above 100000 is not a video dimension and fails.
func parseSides(value, separators string) (int, int, bool) {
	at := strings.IndexAny(value, separators)
	if at < 0 {
		return 0, 0, false
	}
	first, err1 := strconv.Atoi(value[:at])
	second, err2 := strconv.Atoi(strings.TrimLeft(value[at:], separators))
	if err1 != nil || err2 != nil || first <= 0 || second <= 0 || max(first, second) > 100000 {
		return 0, 0, false
	}
	return max(first, second), min(first, second), true
}
