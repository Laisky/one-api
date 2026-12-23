package controller

import (
	"context"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// prepareResponseFallbackInput validates the caller's input, hydrates it from stored state
// and validates the effective turn. Nothing is reserved or dispatched before both forms
// pass. Parameters: ctx carries cancellation, c receives the pending state commit, meta
// supplies ownership and routing and request is the caller's request. Returns: the
// hydrated request with its tool catalog, which conversion and rendering reuse, or the
// refusal.
func prepareResponseFallbackInput(ctx context.Context, c *gin.Context, meta *metalib.Meta, request *openai.ResponseAPIRequest) (*openai.ResponseAPIRequest, *openai.ResponseFallbackToolCatalog, *relaymodel.ErrorWithStatusCode) {
	if request == nil {
		return nil, nil, openai.ErrorWrapper(errors.New("response api request is nil"), "invalid_response_api_request", http.StatusBadRequest)
	}
	options := responseFallbackConversionOptions(meta)
	if _, refusal := admitResponseFallbackInput(request, true, options); refusal != nil {
		return nil, nil, refusal
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, openai.ErrorWrapper(err, "response_fallback_cancelled", http.StatusRequestTimeout)
	}
	hydrated, stateErr := hydrateResponseAPIRequestForFallback(ctx, meta, request, responseFallbackTarget(meta))
	if stateErr != nil {
		return nil, nil, stateErr
	}
	if hydrated == nil {
		return nil, nil, openai.ErrorWrapper(errors.New("response fallback hydration returned no request"), "response_fallback_hydration_failed", http.StatusInternalServerError)
	}
	catalog, refusal := admitResponseFallbackInput(hydrated, false, options)
	if refusal != nil {
		return nil, nil, refusal
	}
	// Hydration returns a clone, so the commit keeps the incremental input.
	capturePendingStateCommit(c, meta, request)
	return hydrated, catalog, nil
}

// admitResponseFallbackInput checks that the fallback can represent request. Parameters:
// allowReferences admits items that hydration still resolves and options are the
// capabilities of the converter. Returns: the catalog of its tools, or the refusal.
func admitResponseFallbackInput(request *openai.ResponseAPIRequest, allowReferences bool, options openai.ResponseFallbackConversionOptions) (*openai.ResponseFallbackToolCatalog, *relaymodel.ErrorWithStatusCode) {
	catalog, refusal := buildResponseFallbackToolCatalog(request, options.PreserveJSONSchema)
	if refusal != nil {
		return nil, refusal
	}
	if err := openai.ValidateResponseAPIFallbackInput(request.Input); err != nil {
		return nil, openai.ErrorWrapper(err, "response_fallback_input_too_large", http.StatusRequestEntityTooLarge)
	}
	return catalog, responseFallbackFidelityError(request.Input, allowReferences, options)
}

// responseFallbackFidelityError maps shared semantic admission errors without exposing input values.
// options are the capabilities the converter will use for the resolved upstream.
func responseFallbackFidelityError(input []any, allowReferences bool, options openai.ResponseFallbackConversionOptions) *relaymodel.ErrorWithStatusCode {
	err := openai.ValidateResponseAPIFallbackFidelityWithOptions(input, allowReferences, options)
	if err == nil {
		return nil
	}
	code, status := "response_fallback_not_supported", http.StatusBadRequest
	if errors.Is(err, openai.ErrResponseFallbackStateNotPortable) {
		// Preserve the existing canonical-state portability error contract even
		// when admission rejects before the state hydrator runs.
		code, status = codeStateNotPortable, http.StatusConflict
	}
	return openai.ErrorWrapper(err, code, status)
}
