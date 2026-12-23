package controller

import (
	"github.com/Laisky/one-api/model"
	adaptorpkg "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// displayResidencyMultiplier returns the surcharge billing applies to every price
// because of the endpoint channel sends model to. Parameters: channel and
// cfg are the channel and its decoded configuration, adaptor its pricing adaptor
// and actual the mapped model. Returns: the factor, 1 without a surcharge.
func displayResidencyMultiplier(channel *model.Channel, cfg model.ChannelConfig, adaptor adaptorpkg.Adaptor, actual string) float64 {
	if channel == nil {
		return 1
	}
	return adaptorpkg.ResidencyMultiplier(adaptor, &meta.Meta{
		ChannelType: channel.Type, BaseURL: channel.GetBaseURL(), ActualModelName: actual,
		Mode: relaymode.ResponseAPI, Config: cfg,
	})
}

// surchargeUnitPrices adds the regional surcharge to the prices a tariff states in
// USD per unit; its token prices already carry it. Parameters: factor is the
// surcharge, changed in place on the freshly built price lists of info. Returns:
// whether info states any price, so the surcharge is worth reporting.
func surchargeUnitPrices(factor float64, info *ModelDisplayInfo) bool {
	priced := info.InputPrice > 0
	scale := func(prices ...*float64) {
		for _, price := range prices {
			*price *= factor
			priced = priced || *price > 0
		}
	}
	scale(&info.ImagePrice)
	surchargeUnitBlocks(scale, info.VideoPricing, info.AudioPricing, info.ImagePricing, info.EmbeddingPricing, info.PerCallPricing, info.PerPagePricing)
	for i := range info.Tiers {
		surchargeUnitBlocks(scale, nil, nil, nil, info.Tiers[i].EmbeddingPricing, nil, nil)
	}
	for i := range info.TimeWindows {
		overlay := &info.TimeWindows[i].Overlay
		surchargeUnitBlocks(scale, overlay.VideoPricing, overlay.AudioPricing, overlay.ImagePricing, overlay.EmbeddingPricing, overlay.PerCallPricing, overlay.PerPagePricing)
		for j := range overlay.Tiers {
			surchargeUnitBlocks(scale, nil, nil, nil, overlay.Tiers[j].EmbeddingPricing, nil, nil)
		}
	}
	return priced
}

// surchargeUnitBlocks scales every price of the given blocks, each of which may be
// nil. Parameters: scale multiplies prices in place, and the others are the price
// blocks of one tariff. It returns nothing.
func surchargeUnitBlocks(scale func(...*float64), video *VideoDisplayPricing, audio *AudioDisplayPricing, image *ImageDisplayPricing, embedding *EmbeddingDisplayPricing, perCall *PerCallDisplayPricing, perPage *PerPageDisplayPricing) {
	if video != nil {
		scale(&video.PerSecondUsd, &video.InputImageUsd)
	}
	if audio != nil {
		scale(&audio.InputPriceUsd, &audio.UsdPerSecond, &audio.PausedUsdPerSecond, &audio.VideoInputUsdPerSecond)
	}
	if image != nil {
		scale(&image.PricePerImageUsd)
	}
	if embedding != nil {
		scale(&embedding.UsdPerImage, &embedding.UsdPerAudioSecond, &embedding.UsdPerVideoFrame, &embedding.UsdPerDocumentPage)
	}
	if perCall != nil {
		scale(&perCall.UsdPerThousandCalls, &perCall.UsdPerCall)
	}
	if perPage != nil {
		scale(&perPage.UsdPerThousandPages, &perPage.UsdPerPage)
	}
}
