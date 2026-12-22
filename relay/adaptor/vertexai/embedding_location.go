package vertexai

import (
	"slices"
	"strings"
)

// geminiEmbeddingLocation returns the location that serves a Gemini embedding model and
// lies in the geography of the channel's region. Google serves each of these models in
// other places and answers 404 elsewhere, as requests to every location showed on
// 2026-12-22: gemini-embedding-2 only globally and in the us and eu multi-regions,
// gemini-embedding-001 only in single regions and the 2-preview only in us-central1.
// Parameters: name is the mapped model and region the channel's region, which may be
// empty. Returns: the location, or "" for any other model.
func geminiEmbeddingLocation(name, region string) string {
	region = strings.ToLower(strings.TrimSpace(region))
	switch strings.ToLower(name) {
	case "gemini-embedding-2":
		switch {
		case region == "us", strings.HasPrefix(region, "us-"):
			return "us"
		case region == "eu", strings.HasPrefix(region, "europe-") && !slices.Contains(nonEUEuropeanRegions, region):
			return "eu"
		default:
			return globalLocation
		}
	case "gemini-embedding-001", "gemini-embedding-2-preview":
		switch {
		case region == "", region == globalLocation, region == "us":
			return "us-central1"
		case region == "eu" && strings.HasSuffix(name, "-001"):
			return "europe-west1"
		default:
			return region
		}
	default:
		return ""
	}
}
