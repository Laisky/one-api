/**
 * Billing-kind predicates for the models page and pricing modal.
 *
 * A zero token price is only "Free" when the model has no other billing
 * surface. Duration-priced models (for example GPT-Live sessions) are billed
 * per active and paused (standby) second, plus a video-input surcharge on
 * active seconds that carry video; their zero token prices are missing token
 * pricing, never an authoritative free tariff.
 */
import type { ModelDisplayTariffData } from './ModelPricingModal';

/** DurationTariff is the subset of an audio tariff that prices time. */
export interface DurationTariff {
  usd_per_second?: number;
  paused_usd_per_second?: number;
  /** USD surcharge per active second with video input, added to usd_per_second for those seconds. */
  video_input_usd_per_second?: number;
}

/** SECONDS_PER_MINUTE converts a per-second price to its published per-minute form. */
export const SECONDS_PER_MINUTE = 60;

/**
 * hasDurationPricing reports whether an audio tariff bills by time.
 * @param audio - The audio tariff, possibly absent.
 * @returns True when the active, paused (standby) or video-input per-second price is positive.
 */
export function hasDurationPricing(audio?: DurationTariff): boolean {
  return (audio?.usd_per_second ?? 0) > 0 || (audio?.paused_usd_per_second ?? 0) > 0 || (audio?.video_input_usd_per_second ?? 0) > 0;
}

/**
 * isDurationOnlyTariff reports a tariff priced only per second, with no token,
 * tier, per-call or per-page price. Such a tariff must not render token prices.
 * @param tariff - A complete display tariff.
 * @returns True when duration pricing is the model's only billing surface.
 */
export function isDurationOnlyTariff(tariff: ModelDisplayTariffData): boolean {
  return (
    hasDurationPricing(tariff.audio_pricing) &&
    !(tariff.input_price > 0) &&
    !(tariff.output_price > 0) &&
    !tariff.tiers?.length &&
    !tariff.per_call_pricing &&
    !tariff.per_page_pricing
  );
}

/**
 * hasNonTokenPricing reports whether a model carries pricing that is not per
 * input/output token: flat per-call, per-processed-page, per-image, per-second
 * (video, or active, paused and video-input session time), or per-unit embedding billing. It
 * distinguishes "truly free" from "non-token billed" when token-price columns
 * would otherwise show $0 as "Free".
 * @param data - A complete display tariff.
 * @returns True when any non-token price is positive.
 */
export function hasNonTokenPricing(data: ModelDisplayTariffData): boolean {
  if (data.per_call_pricing && ((data.per_call_pricing.usd_per_thousand_calls ?? 0) > 0 || (data.per_call_pricing.usd_per_call ?? 0) > 0))
    return true;
  if (data.per_page_pricing && ((data.per_page_pricing.usd_per_thousand_pages ?? 0) > 0 || (data.per_page_pricing.usd_per_page ?? 0) > 0))
    return true;
  if ((data.image_price ?? 0) > 0) return true;
  if (data.image_pricing && (data.image_pricing.price_per_image_usd ?? 0) > 0) return true;
  if (data.video_pricing && (data.video_pricing.per_second_usd ?? 0) > 0) return true;
  if (hasDurationPricing(data.audio_pricing)) return true;
  if (data.embedding_pricing) {
    const e = data.embedding_pricing;
    if ((e.usd_per_image ?? 0) > 0) return true;
    if ((e.usd_per_audio_second ?? 0) > 0) return true;
    if ((e.usd_per_video_frame ?? 0) > 0) return true;
    if ((e.usd_per_document_page ?? 0) > 0) return true;
  }
  return false;
}
