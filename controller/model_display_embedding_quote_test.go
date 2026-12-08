package controller

import (
	"cmp"

	"github.com/Laisky/one-api/relay/billing/ratio"
)

// displayedEmbeddingQuote prices a modality receipt from displayed prices the
// way billing does: an unpriced modality follows the text price, and an
// unpriced text modality follows the input price. Parameters: shown is the
// displayed embedding block (nil for none), inputPrice the displayed USD per
// million input tokens, and text, image and video the token counts. Returns:
// the quota, before billing's rounding up.
func displayedEmbeddingQuote(shown *EmbeddingDisplayPricing, inputPrice float64, text, image, video int) float64 {
	textPrice, imagePrice, videoPrice := inputPrice, 0.0, 0.0
	if shown != nil {
		textPrice = cmp.Or(shown.TextTokenPrice, inputPrice)
		imagePrice, videoPrice = shown.ImageTokenPrice, shown.VideoTokenPrice
	}
	imagePrice, videoPrice = cmp.Or(imagePrice, textPrice), cmp.Or(videoPrice, textPrice)
	return (float64(text)*textPrice + float64(image)*imagePrice + float64(video)*videoPrice) * ratio.MilliTokensUsd
}
