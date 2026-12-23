import { describe, expect, it } from 'vitest';

import { hasDurationPricing, hasNonTokenPricing, isDurationOnlyTariff } from './duration-pricing';
import type { ModelDisplayTariffData } from './ModelPricingModal';

const gptLive: ModelDisplayTariffData = {
  input_price: 0,
  cached_input_price: 0,
  output_price: 0,
  audio_pricing: { usd_per_second: 0.05 / 60, paused_usd_per_second: 0.02 / 60, video_input_usd_per_second: 0.02 / 60 },
};

describe('duration pricing predicates', () => {
  it('recognizes active, paused or video-input per-second prices as duration pricing', () => {
    expect(hasDurationPricing(gptLive.audio_pricing)).toBe(true);
    expect(hasDurationPricing({ paused_usd_per_second: 0.001 })).toBe(true);
    expect(hasDurationPricing({ usd_per_second: 0.001 })).toBe(true);
    expect(hasDurationPricing({ video_input_usd_per_second: 0.001 })).toBe(true);
    expect(hasDurationPricing({ usd_per_second: 0, paused_usd_per_second: 0, video_input_usd_per_second: 0 })).toBe(false);
    expect(hasDurationPricing(undefined)).toBe(false);
  });

  it('treats a duration-only tariff as non-token billed, never free', () => {
    expect(isDurationOnlyTariff(gptLive)).toBe(true);
    expect(hasNonTokenPricing(gptLive)).toBe(true);
    const pausedOnly: ModelDisplayTariffData = { input_price: 0, output_price: 0, audio_pricing: { paused_usd_per_second: 0.0003 } };
    expect(isDurationOnlyTariff(pausedOnly)).toBe(true);
    expect(hasNonTokenPricing(pausedOnly)).toBe(true);
    const surchargeOnly: ModelDisplayTariffData = {
      input_price: 0,
      output_price: 0,
      audio_pricing: { video_input_usd_per_second: 0.0003 },
    };
    expect(isDurationOnlyTariff(surchargeOnly)).toBe(true);
    expect(hasNonTokenPricing(surchargeOnly)).toBe(true);
  });

  it('keeps token-priced and truly free models out of the duration-only kind', () => {
    // whisper-1 has both a token price and a duration price.
    const whisper: ModelDisplayTariffData = { input_price: 6, output_price: 6, audio_pricing: { usd_per_second: 0.0001 } };
    expect(isDurationOnlyTariff(whisper)).toBe(false);
    expect(isDurationOnlyTariff({ input_price: 0, output_price: 0 })).toBe(false);
    expect(hasNonTokenPricing({ input_price: 0, output_price: 0 })).toBe(false);
    expect(isDurationOnlyTariff({ ...gptLive, per_call_pricing: { usd_per_call: 0.01 } })).toBe(false);
    expect(isDurationOnlyTariff({ ...gptLive, tiers: [{ input_price: 1, output_price: 2, input_token_threshold: 0 }] })).toBe(false);
  });
});
