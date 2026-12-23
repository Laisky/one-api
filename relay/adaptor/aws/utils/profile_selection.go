package utils

import (
	"context"
	"slices"
	"strings"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
)

// ConvertModelID2CrossRegionProfile selects the cross-region inference profile a
// model is invoked through from region and logs the choice. Parameters: ctx
// carries the request logger, model is the Bedrock model ID and region the
// channel's source region. Returns: the profile ID, or model itself when no
// profile covers it.
func ConvertModelID2CrossRegionProfile(ctx context.Context, model, region string) string {
	profile := CrossRegionProfile(model, region)
	lg := gmw.GetLogger(ctx)
	lg.Debug("selected Bedrock inference profile",
		zap.String("model", model),
		zap.String("region", region),
		zap.String("cross_region_profile", profile),
		zap.Bool("raw_model_id", profile == model))
	return profile
}

// CrossRegionProfile returns the inference profile ID a model is invoked through
// from region: the global profile where the region may source it, otherwise the
// profile of the region's geography, otherwise the model ID itself. Dispatch and
// pricing share it, so the location that is priced is the one that is called.
// Parameters: model is the Bedrock model ID and region the source region.
func CrossRegionProfile(model, region string) string {
	if slices.Contains(GlobalProfileSourceRegions[model], region) {
		return "global." + model
	}
	for _, prefix := range regionPrefixes(region) {
		if profile := prefix + "." + model; slices.Contains(CrossRegionInferences, profile) {
			return profile
		}
	}
	return model
}

// regionPrefixes returns the geographies whose inference profiles a Region uses.
// Parameters: region is the source Region. Returns: the profile prefixes, best first,
// none for an unknown Region.
func regionPrefixes(region string) []string {
	switch region {
	case "ap-southeast-2", "ap-southeast-4":
		return []string{"apac", "au"}
	case "ap-northeast-1", "ap-northeast-3":
		return []string{"jp", "apac"}
	}
	if strings.HasPrefix(region, "us-gov-") {
		return []string{"us-gov"}
	}
	switch area, _, _ := strings.Cut(region, "-"); area {
	case "us", "ca", "sa": // Canada and South America use the US profiles.
		return []string{"us"}
	case "eu", "au":
		return []string{area}
	case "ap":
		return []string{"apac"}
	}
	return nil
}

// RequiresInferenceProfile reports whether Bedrock refuses on-demand calls of the bare
// model ID. Older models keep their routing without this check. Parameters: modelID is
// the Bedrock model ID. Returns: the answer.
func RequiresInferenceProfile(modelID string) bool {
	switch modelID {
	case "anthropic.claude-fable-5-2", "anthropic.claude-mythos-5-2",
		"anthropic.claude-opus-5-6", "anthropic.claude-sonnet-5-6":
		return true
	}
	return false
}

// InferenceScope is where Bedrock may process a request, which decides the
// residency part of its price.
type InferenceScope int

const (
	// ScopeUnknown means the target does not reveal its location or partition.
	ScopeUnknown InferenceScope = iota
	// ScopeGlobal is a global inference profile.
	ScopeGlobal
	// ScopeRegional is one region or one geography of the commercial partition.
	// An application profile in it does not reveal whether it copies a global one.
	ScopeRegional
	// ScopeGovCloud is the AWS GovCloud (US) partition.
	ScopeGovCloud
)

// profileGeographies lists the geography prefixes of regional inference profiles.
var profileGeographies = []string{"us", "eu", "apac", "jp", "au", "ca", "in"}

// TargetScope returns where Bedrock processes requests for an invocation target.
// Parameters: target is a model ID, an inference profile ID or an ARN, and region
// is the channel's source region, which matters for a target without its own.
func TargetScope(target, region string) InferenceScope {
	target, region = strings.ToLower(strings.TrimSpace(target)), strings.ToLower(strings.TrimSpace(region))
	if strings.HasPrefix(target, "arn:") {
		// arn:partition:bedrock:region:account:type/id
		fields := strings.SplitN(target, ":", 6)
		if len(fields) != 6 || fields[2] != "bedrock" {
			return ScopeUnknown
		}
		switch {
		case fields[1] == "aws-us-gov" || strings.HasPrefix(fields[3], "us-gov-"):
			return ScopeGovCloud
		case fields[1] != "aws":
			return ScopeUnknown
		}
		if id, isProfile := strings.CutPrefix(fields[5], "inference-profile/"); isProfile && strings.HasPrefix(id, "global.") {
			return ScopeGlobal
		}
		return ScopeRegional
	}
	if strings.HasPrefix(region, "us-gov-") {
		return ScopeGovCloud
	}
	prefix, _, _ := strings.Cut(target, ".")
	switch {
	case prefix == "us-gov":
		return ScopeGovCloud
	case prefix == "global":
		return ScopeGlobal
	case prefix == "anthropic", slices.Contains(profileGeographies, prefix):
		return ScopeRegional
	default:
		return ScopeUnknown
	}
}
