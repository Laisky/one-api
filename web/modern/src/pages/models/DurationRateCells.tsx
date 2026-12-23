import { SECONDS_PER_MINUTE, type DurationTariff } from './duration-pricing';
import type { TrFn } from './pricing-format';
import { PriceCell } from './PricingPrimitives';

/**
 * DurationRateCells renders a duration tariff's active and paused (standby)
 * per-second prices and its video-input surcharge (added to the active rate
 * for active seconds that carry video), each with its per-minute equivalent,
 * the unit providers publish. An absent or zero rate renders nothing: it is
 * unpriced, never free.
 * @param pricing - The audio tariff carrying the per-second prices.
 * @param tr - Translation function for the model-detail namespace.
 * @returns The price cells for a PriceGrid, or nothing without a duration price.
 */
export function DurationRateCells({ pricing, tr }: { pricing?: DurationTariff; tr: TrFn }) {
  const active = pricing?.usd_per_second ?? 0;
  const paused = pricing?.paused_usd_per_second ?? 0;
  const videoInput = pricing?.video_input_usd_per_second ?? 0;
  // A session with a separate standby price names its main rate "active".
  const activeLabel = paused > 0 ? tr('active_rate', 'Active Rate') : tr('base_rate', 'Base Rate');
  const standbyLabel = tr('standby_rate', 'Standby Rate');
  const videoInputLabel = tr('video_input_surcharge', 'Video Input Surcharge');
  return (
    <>
      {active > 0 && (
        <>
          <PriceCell label={activeLabel} sublabel={tr('per_second', 'per second')} value={active} tr={tr} raw />
          <PriceCell label={activeLabel} sublabel={tr('per_minute', 'per minute')} value={active * SECONDS_PER_MINUTE} tr={tr} raw />
        </>
      )}
      {paused > 0 && (
        <>
          <PriceCell label={standbyLabel} sublabel={tr('per_second', 'per second')} value={paused} tr={tr} raw />
          <PriceCell label={standbyLabel} sublabel={tr('per_minute', 'per minute')} value={paused * SECONDS_PER_MINUTE} tr={tr} raw />
        </>
      )}
      {videoInput > 0 && (
        <>
          <PriceCell label={videoInputLabel} sublabel={tr('per_second', 'per second')} value={videoInput} tr={tr} raw />
          <PriceCell
            label={videoInputLabel}
            sublabel={tr('per_minute', 'per minute')}
            value={videoInput * SECONDS_PER_MINUTE}
            tr={tr}
            raw
          />
        </>
      )}
    </>
  );
}
