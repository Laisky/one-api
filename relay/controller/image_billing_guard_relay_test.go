package controller

import (
	"fmt"
	"math"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// imageBillingGuardBalance is the starting user and token quota of the image
// billing guard cases.
const imageBillingGuardBalance = int64(10_000_000)

// TestStrictGPTImageStreamSumsEachReceiptsProvenInput drives a complete n=2
// GPT Image 2.5 stream whose two final-image receipts each omit a different
// counter: the first states input_tokens but no total, the second states a
// total but no input_tokens. Each proves 50 input tokens, so the complete
// stream must settle 100 input tokens (the 50 not classified by modality at
// the larger $8 image rate) plus both images' output, not the 50 input tokens
// the summed raw counters show. Parameters: t runs the case. Returns: none.
func TestStrictGPTImageStreamSumsEachReceiptsProvenInput(t *testing.T) {
	stream := imageStreamFrames(false, 0,
		`{"input_tokens":50,"output_tokens":1756,"input_tokens_details":{"text_tokens":50,"image_tokens":0}}`,
		`{"output_tokens":1756,"total_tokens":1806}`)
	res := runStrictImageRelay(t, strictImageRelayCase{
		requestID: "image-guard-stream-mixed-receipts", channelType: channeltype.OpenAICompatible, model: "gpt-image-2.5-sunburst",
		path: "/v1/images/generations", contentType: "application/json",
		body:    []byte(`{"model":"gpt-image-2.5-sunburst","prompt":"A lighthouse","size":"1024x1024","quality":"high","stream":true,"n":2}`),
		balance: imageBillingGuardBalance, respond: streamImageResponse(stream, false),
	})
	hold := expectedDefaultImageHold(1756, 30, 5, len("A lighthouse"), 2)
	// 50 x $5 text + 50 x $8 unclassified + 3,512 x $30 output, at 500,000
	// quota per USD.
	const charge = int64((50*5 + 50*8 + 3512*30) / 2)
	requireStrictImageSettled(t, res, imageBillingGuardBalance, hold, charge, "provider_tokens_upper_bound")
	require.Equal(t, true, res.consume.Metadata["billing_estimated"])
}

// TestImageReservationRejectsUnrepresentableQuota sends an image count whose
// reservation does not fit in int64 quota. With a $0.04 per-image tariff
// (20,000 quota) the count 922,337,203,685,478 makes the product wrap to a
// small positive hold (8,384 quota), so an unchecked multiplication admits
// and forwards a request for nearly a quadrillion images. The request must be
// refused before any reservation and before the provider is called.
// Parameters: t runs the cases. Returns: none.
func TestImageReservationRejectsUnrepresentableQuota(t *testing.T) {
	for _, tc := range []struct {
		name, model, configs string
		n                    string
	}{
		{name: "per_image_tariff_wraps_to_small_hold", model: "acme-image-render",
			configs: `{"acme-image-render":{"image":{"price_per_image_usd":0.04}}}`, n: "922337203685478"},
		{name: "per_image_tariff_max_count", model: "acme-image-render",
			configs: `{"acme-image-render":{"image":{"price_per_image_usd":0.04}}}`, n: "9223372036854775807"},
		{name: "ratio_priced_max_count", model: "acme-image-render",
			configs: `{"acme-image-render":{"ratio":7.5}}`, n: "9223372036854775807"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runStrictImageRelay(t, strictImageRelayCase{
				requestID: "image-guard-overflow-" + tc.name, channelType: channeltype.OpenAICompatible, model: tc.model,
				path: "/v1/images/generations", contentType: "application/json",
				body:    []byte(fmt.Sprintf(`{"model":%q,"prompt":"A lighthouse","n":%s}`, tc.model, tc.n)),
				configs: tc.configs, usage: `null`, balance: imageBillingGuardBalance,
			})
			requireStrictImageRefusedBeforeUpstream(t, res, imageBillingGuardBalance, http.StatusBadRequest, "image_quota_out_of_range")
		})
	}
}

// TestLegacyGPTImageStreamKeepsKnownPartialImageCost covers a gpt-image-2
// stream (additive per-image billing) that delivered two partial images and
// then ended without its final image. OpenAI bills each streamed partial
// image as 100 extra output tokens whether or not the final image arrives, so
// those 200 tokens at $30/M (3,000 quota) are known consumption: the charge is
// the per-image hold plus them, flagged as an incomplete-stream estimate,
// never the hold alone. Parameters: t runs the case. Returns: none.
func TestLegacyGPTImageStreamKeepsKnownPartialImageCost(t *testing.T) {
	const hold = int64(105_500) // gpt-image-2 high 1024x1024 at $0.211.
	stream := imageStreamFrames(false, 2)
	res := runStrictImageRelay(t, strictImageRelayCase{
		requestID: "image-guard-legacy-partials-only", channelType: channeltype.OpenAICompatible, model: "gpt-image-2",
		path: "/v1/images/generations", contentType: "application/json",
		body:    []byte(`{"model":"gpt-image-2","prompt":"A lighthouse","size":"1024x1024","quality":"high","stream":true,"partial_images":2}`),
		balance: imageBillingGuardBalance, respond: streamImageResponse(stream, false),
	})
	require.Nil(t, res.err)
	require.Equal(t, stream, string(res.clientBody))
	require.Equal(t, imageBillingGuardBalance-hold, res.userAtUpstream)
	const charge = hold + 3_000
	require.Equal(t, imageBillingGuardBalance-charge, res.userQuota)
	require.Equal(t, imageBillingGuardBalance-charge, res.tokenQuota)
	require.NotNil(t, res.consume)
	require.Equal(t, int(charge), res.consume.Quota)
	require.Equal(t, imageStreamReceiptIncompleteReason, res.consume.Metadata["billing_estimate_reason"])
}

// mustImageBaseQuota returns calculateImageBaseQuota for representable test
// tariffs. Parameters: t fails the test on an error, and the remaining
// arguments are calculateImageBaseQuota's. Returns: the quota.
func mustImageBaseQuota(t testing.TB, imagePriceUsd, ratio, imageCostRatio, groupRatio float64, count int) int64 {
	t.Helper()
	quota, err := calculateImageBaseQuota(imagePriceUsd, ratio, imageCostRatio, groupRatio, count)
	require.NoError(t, err)
	return quota
}

// TestCheckedImageQuotaProduct pins the overflow boundary of the per-image
// product: the largest representable product is returned exactly, one image
// more is refused, and non-finite per-image quotas are refused rather than
// converted. Parameters: t runs the cases. Returns: none.
func TestCheckedImageQuotaProduct(t *testing.T) {
	const perImage = 20_000
	maxCount := int(math.MaxInt64 / perImage)
	got, err := checkedImageQuotaProduct(perImage, maxCount)
	require.NoError(t, err)
	require.Equal(t, int64(perImage)*int64(maxCount), got)
	_, err = checkedImageQuotaProduct(perImage, maxCount+1)
	require.ErrorIs(t, err, errImageQuotaOutOfRange)
	_, err = checkedImageQuotaProduct(float64(math.MaxInt64), 1)
	require.ErrorIs(t, err, errImageQuotaOutOfRange, "2^63 itself is not an int64")
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err = checkedImageQuotaProduct(bad, 1)
		require.ErrorIs(t, err, errImageQuotaOutOfRange)
	}
	for _, free := range []struct {
		perImage float64
		count    int
	}{{0, 5}, {-3, 5}, {perImage, 0}, {perImage, -1}} {
		got, err = checkedImageQuotaProduct(free.perImage, free.count)
		require.NoError(t, err)
		require.Zero(t, got)
	}
}
