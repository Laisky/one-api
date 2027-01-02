package muapi

// discoveryModels contains representative catalog IDs, not a routing allowlist.
// Request-specific quotes provide prices; no static tariff is inferred here.
// Additional native text-to-video endpoint slugs verified 2027-01-02:
// https://muapi.ai/playground/wan3.0-text-to-video
// https://muapi.ai/playground/kling-4.0-text-to-video
var discoveryModels = []string{
	"veo3-fast",
	"kling-v2.6-pro",
	"seedance-2.5-text-to-video",
	"wan2.6-t2v",
	"runway-gen-4",
	"wan3.0-text-to-video",
	"kling-4.0-text-to-video",
}
