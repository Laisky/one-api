import { Badge } from '@/components/ui/badge';
import { cn } from '@/lib/utils';
import { AudioTariffDetails } from './AudioTariffDetails';
import type { EmbeddingPricingData, TimeWindowData } from './ModelPricingModal';
import { PerPageWindowCell } from './PerPagePricing';
import { PriceCell, PriceGrid, PricingSection } from './PricingPrimitives';
import { formatUsd, type TrFn } from './pricing-format';
import { mergeEmbeddingPricing, tierEmbeddingPriceItems } from './tier-embedding';
import { TierEmbeddingPrices } from './TierEmbeddingPrices';
import { formatTierThreshold } from './tier-threshold';
import { NO_ACTIVE_TIME_WINDOW, UNRESOLVED_TIME_WINDOWS, type TimeWindowSnapshot } from './time-window';

/**
 * ModelPricingWindows preserves all source rules while collapsing expired valid schedules.
 * Parameters: windows is the model's window list; snapshot is the live window
 * snapshot shared with the current-tariff selection (see useTimeWindowSnapshot);
 * activeWindowName is the server-evaluated window name used when the browser
 * cannot evaluate the schedules; tr and locale localize labels and clock times.
 * Returns: the time-of-day pricing section, or null when the model has no windows.
 */
export function ModelPricingWindows({
  windows,
  snapshot,
  activeWindowName,
  embeddingPricing,
  tr,
  locale,
}: {
  windows: TimeWindowData[] | undefined;
  snapshot: TimeWindowSnapshot;
  activeWindowName?: string;
  embeddingPricing?: EmbeddingPricingData;
  tr: TrFn;
  locale: string;
}) {
  const { activeIndex: activeTimeWindowIndex, historicalIndices } = snapshot;
  if (!windows?.length) return null;
  const historical = new Set(historicalIndices);
  const renderWindow = (window: TimeWindowData, index: number) => {
    const label = window.name || `${tr('window_name', 'Window')} ${index + 1}`;
    // The complete block billing applies while the window matches (effective_pricing); servers without it
    // are approximated by merging the sparse overlay onto the base block, as billing does. Tier rows reprice it.
    const windowEmbedding =
      window.effective_pricing?.embedding_pricing ?? mergeEmbeddingPricing(embeddingPricing, window.overlay.embedding_pricing);
    const overlayEmbeddingPriced = tierEmbeddingPriceItems(window.overlay.embedding_pricing, undefined, tr).length > 0;
    const tiersHaveEmbedding = Boolean(window.overlay.tiers?.some((tier) => tier.embedding_pricing));
    // Fall back to the server-rendered name only when the browser cannot
    // evaluate the schedules itself (missing timezone data).
    const isActive =
      activeTimeWindowIndex === UNRESOLVED_TIME_WINDOWS
        ? Boolean(activeWindowName && window.name === activeWindowName)
        : activeTimeWindowIndex !== NO_ACTIVE_TIME_WINDOW && activeTimeWindowIndex === index;
    return (
      <div
        key={`${label}-${index}`}
        aria-current={isActive ? 'true' : undefined}
        className={cn(
          'rounded-lg border p-3 transition-colors',
          isActive ? 'border-accent/50 bg-accent/[0.07] ring-1 ring-accent/20' : 'bg-muted/20'
        )}
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className={cn('font-medium', isActive && 'text-accent')}>{label}</div>
          {isActive && (
            <Badge variant="outline" className="gap-1.5 border-accent/40 bg-accent/10 text-xs text-accent">
              <span className="relative flex h-1.5 w-1.5">
                <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-accent opacity-60 reduce-motion:hidden" />
                <span className="relative inline-flex h-1.5 w-1.5 rounded-full bg-accent" />
              </span>
              {tr('window_active', 'Active now')}
            </Badge>
          )}
        </div>
        <div className="mt-2 flex flex-wrap gap-1.5 text-xs text-muted-foreground">
          <Badge variant="outline" className="font-mono text-[11px]">
            {formatWindowSchedule(window, locale)}
          </Badge>
          <Badge variant="outline" className="text-[11px]">
            {tr('window_timezone', 'Timezone')}: {window.timezone || 'UTC'}
          </Badge>
          {window.days_of_week && window.days_of_week.length > 0 && (
            <Badge variant="outline" className="text-[11px]">
              {tr('window_days', 'Days')}: {formatWeekdays(window.days_of_week, tr)}
            </Badge>
          )}
          {(window.date_from || window.date_to) && (
            <Badge variant="outline" className="text-[11px]">
              {tr('window_dates', 'Dates')}: {window.date_from || '...'} - {window.date_to || '...'}
            </Badge>
          )}
        </div>
        <div className="mt-3">
          <PriceGrid>
            {window.overlay.input_price !== undefined && window.overlay.input_price > 0 && (
              <PriceCell label={tr('input', 'Input')} sublabel={tr('per_1m', 'per 1M tokens')} value={window.overlay.input_price} tr={tr} />
            )}
            {window.overlay.output_price !== undefined && window.overlay.output_price > 0 && (
              <PriceCell
                label={tr('output', 'Output')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={window.overlay.output_price}
                tr={tr}
              />
            )}
            {window.overlay.cached_input_price !== undefined && window.overlay.cached_input_price > 0 && (
              <PriceCell
                label={tr('cached_read', 'Cache Read')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={window.overlay.cached_input_price}
                tr={tr}
              />
            )}
            {window.overlay.cache_write_5m_price !== undefined && window.overlay.cache_write_5m_price > 0 && (
              <PriceCell
                label={tr('cache_write_5m', '5-min Cache Write')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={window.overlay.cache_write_5m_price}
                tr={tr}
              />
            )}
            {window.overlay.cache_write_1h_price !== undefined && window.overlay.cache_write_1h_price > 0 && (
              <PriceCell
                label={tr('cache_write_1h', '1-hour Cache Write')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={window.overlay.cache_write_1h_price}
                tr={tr}
              />
            )}
            {window.overlay.cache_write_12h_price !== undefined && window.overlay.cache_write_12h_price > 0 && (
              <PriceCell
                label={tr('cache_write_12h', '12-hour Cache Write')}
                sublabel={tr('per_1m', 'per 1M tokens')}
                value={window.overlay.cache_write_12h_price}
                tr={tr}
              />
            )}
            {window.overlay.per_call_pricing?.usd_per_thousand_calls !== undefined && (
              <PriceCell
                label={tr('per_call_pricing', 'Per-call Pricing')}
                sublabel={tr('per_1k_calls', 'per 1K calls')}
                value={window.overlay.per_call_pricing.usd_per_thousand_calls}
                tr={tr}
                raw
              />
            )}
            <PerPageWindowCell pricing={window.overlay.per_page_pricing} tr={tr} />
            {window.overlay.image_pricing?.price_per_image_usd !== undefined && window.overlay.image_pricing.price_per_image_usd > 0 && (
              <PriceCell
                label={tr('image_pricing', 'Image Pricing')}
                sublabel={tr('per_image', 'per image')}
                value={window.overlay.image_pricing.price_per_image_usd}
                tr={tr}
                raw
              />
            )}
            {window.overlay.video_pricing?.per_second_usd !== undefined && window.overlay.video_pricing.per_second_usd > 0 && (
              <PriceCell
                label={tr('video_pricing', 'Video Pricing')}
                sublabel={tr('per_second', 'per second')}
                value={window.overlay.video_pricing.per_second_usd}
                tr={tr}
                raw
              />
            )}
            <AudioTariffDetails pricing={window.overlay.audio_pricing} />
            {window.overlay.audio_pricing?.usd_per_second !== undefined && window.overlay.audio_pricing.usd_per_second > 0 && (
              <PriceCell
                label={tr('audio_pricing', 'Audio Pricing')}
                sublabel={tr('per_second', 'per second')}
                value={window.overlay.audio_pricing.usd_per_second}
                tr={tr}
                raw
              />
            )}
            {(window.overlay.audio_pricing?.paused_usd_per_second ?? 0) > 0 && (
              <PriceCell
                label={tr('standby_rate', 'Standby Rate')}
                sublabel={tr('per_second', 'per second')}
                value={window.overlay.audio_pricing?.paused_usd_per_second ?? 0}
                tr={tr}
                raw
              />
            )}
            {(window.overlay.audio_pricing?.video_input_usd_per_second ?? 0) > 0 && (
              <PriceCell
                label={tr('video_input_surcharge', 'Video Input Surcharge')}
                sublabel={tr('per_second', 'per second')}
                value={window.overlay.audio_pricing?.video_input_usd_per_second ?? 0}
                tr={tr}
                raw
              />
            )}
          </PriceGrid>
          {overlayEmbeddingPriced && (
            <div className="mt-3 rounded-lg border bg-muted/30 p-3 text-xs">
              <div className="mb-1 font-semibold uppercase tracking-widest text-muted-foreground">
                {tr('embedding_pricing', 'Embedding Pricing')}
              </div>
              <div className="font-mono">
                <TierEmbeddingPrices pricing={windowEmbedding} reference={embeddingPricing} tr={tr} />
              </div>
            </div>
          )}
          {window.overlay.tiers && window.overlay.tiers.length > 0 && (
            <div className="mt-3 overflow-x-auto">
              <table className="w-full text-xs">
                <thead>
                  <tr className="border-b text-muted-foreground">
                    <th className="py-1.5 pr-3 text-left font-medium">{tr('tier_threshold', 'Threshold')}</th>
                    <th className="px-3 py-1.5 text-left font-medium">{tr('input', 'Input')}</th>
                    <th className="px-3 py-1.5 text-left font-medium">{tr('output', 'Output')}</th>
                    {tiersHaveEmbedding && <th className="px-3 py-1.5 text-left font-medium">{tr('tier_embedding', 'Embedding')}</th>}
                  </tr>
                </thead>
                <tbody>
                  {window.overlay.tiers.map((tier, tierIndex) => (
                    <tr key={tierIndex} className="border-b border-dashed last:border-0">
                      <td className="py-1.5 pr-3">
                        <Badge variant="outline" className="text-[11px]">
                          {formatTierThreshold(tier, tr('input', 'Input'), tr('output', 'Output'))}
                        </Badge>
                      </td>
                      <td className="px-3 py-1.5 font-mono">{formatUsd(tier.input_price)}</td>
                      <td className="px-3 py-1.5 font-mono">{formatUsd(tier.output_price)}</td>
                      {tiersHaveEmbedding && (
                        <td className="px-3 py-1.5 font-mono">
                          <TierEmbeddingPrices pricing={tier.embedding_pricing} reference={windowEmbedding} tr={tr} />
                        </td>
                      )}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </div>
    );
  };

  return (
    <PricingSection title={tr('time_pricing', 'Time-of-day Pricing')} icon="time">
      <div className="space-y-3">
        {windows.map((window, index) => (historical.has(index) ? null : renderWindow(window, index)))}
        {historicalIndices.length > 0 && (
          <details className="rounded-lg border p-3">
            <summary className="cursor-pointer text-sm font-medium">
              {tr('historical_pricing', 'Historical pricing')} ({historicalIndices.length})
            </summary>
            <div className="mt-3 space-y-3">{historicalIndices.map((index) => renderWindow(windows[index], index))}</div>
          </details>
        )}
      </div>
    </PricingSection>
  );
}

function formatWindowSchedule(window: TimeWindowData, locale: string): string {
  return (window.ranges || []).map((range) => `${formatClockTime(range.start, locale)}-${formatClockTime(range.end, locale)}`).join(', ');
}

function formatClockTime(value: string, locale: string): string {
  const match = /^(\d{2}):(\d{2})$/.exec(value);
  if (!match) {
    return value;
  }
  const date = new Date(Date.UTC(2026, 0, 1, Number(match[1]), Number(match[2])));
  return new Intl.DateTimeFormat(locale || undefined, {
    hour: 'numeric',
    minute: '2-digit',
    timeZone: 'UTC',
  }).format(date);
}

function formatWeekdays(days: number[], tr: TrFn): string {
  return days.map((day) => tr(`weekday_${day}`, weekdayFallback(day))).join(', ');
}

function weekdayFallback(day: number): string {
  return ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'][day] || String(day);
}
