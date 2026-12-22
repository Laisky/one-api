package controller

import (
	"encoding/json"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// processingRequester is implemented by converted provider requests that state
// price-changing processing controls.
type processingRequester interface {
	// RequestedProcessing returns the inference speed and location the request
	// asks for, each empty when the request leaves it to the provider.
	RequestedProcessing() (speed, inferenceGeo string)
}

// requestedProcessing returns the processing controls of a provider request.
// Parameters: payload is a converted request or a raw Claude Messages body.
// Returns: the inference speed and location, each empty when not requested.
func requestedProcessing(payload any) (speed, inferenceGeo string) {
	switch request := payload.(type) {
	case processingRequester:
		return request.RequestedProcessing()
	case json.RawMessage:
		return anthropic.RequestedProcessing(request)
	case []byte:
		return anthropic.RequestedProcessing(request)
	default:
		return "", ""
	}
}

// requestedProcessingUsage copies the inference speed and location a provider
// request asks for onto its admission usage, so the reservation covers their
// price multipliers. Parameters: payload is the converted provider request or a
// raw Claude Messages body, and usage the estimated prompt usage, which is not
// modified. Returns: usage itself when the payload requests no such processing,
// otherwise an annotated copy.
func requestedProcessingUsage(payload any, usage *relaymodel.Usage) *relaymodel.Usage {
	if usage == nil {
		return nil
	}
	speed, geo := requestedProcessing(payload)
	return processingUsage(speed, geo, usage)
}

// loweredProcessingUsage is requestedProcessingUsage for a Responses request that
// is lowered to Claude Messages after quota admission, so no converted request
// exists yet. Parameters: c carries the inbound body, meta the mapped metadata,
// request the lowered chat request and usage the estimated prompt usage, which is
// not modified. Returns: usage itself for every other target, and otherwise a copy
// that also declares the whole prompt as a cache write when the request asks for
// automatic prompt caching, whose control only the inbound body carries.
func loweredProcessingUsage(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, usage *relaymodel.Usage) *relaymodel.Usage {
	if usage == nil || request == nil || !responseFallbackLowersToClaude(meta) {
		return usage
	}
	speed, geo, control := anthropic.InboundProcessing(c, meta.ActualModelName, request.ExtraBody)
	usage = processingUsage(speed, geo, usage)
	writes := controlledCacheWrites(control)
	if !writes.any() {
		return usage
	}
	annotated := *usage
	annotated.PromptCache = relaymodel.PromptCacheIncluded
	if writes.write1h {
		annotated.CacheWrite1hTokens = annotated.PromptTokens
	} else {
		annotated.CacheWrite5mTokens = annotated.PromptTokens
	}
	return &annotated
}

// processingUsage returns usage with the requested speed and geo. usage must not
// be nil; it is returned itself when both are empty and copied otherwise.
func processingUsage(speed, geo string, usage *relaymodel.Usage) *relaymodel.Usage {
	if speed == "" && geo == "" {
		return usage
	}
	annotated := *usage
	annotated.Speed, annotated.InferenceGeo = speed, geo
	return &annotated
}
