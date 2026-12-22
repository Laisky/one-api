import type { LogMetadata } from '@/types/log';

/** CacheWriteSummary holds the billed cache-write token counts of one log, by cache lifetime. */
export interface CacheWriteSummary {
  fiveMinute: number;
  oneHour: number;
  twelveHour: number;
}

/** ProcessingSummary holds the processing facts billing recorded for one log; a field is absent when standard prices applied. */
export interface ProcessingSummary {
  /** Canonical name of the processing tier whose price was charged. */
  serviceTier?: string;
  /** Factor that processing tier, speed and location applied to the standard token prices. */
  multiplier?: number;
}

/**
 * coerceTokenCount reads one token count from untyped metadata.
 * @param value - Raw metadata value.
 * @returns The integer count, or zero for a missing or non-finite value.
 */
function coerceTokenCount(value: unknown): number {
  if (typeof value !== 'number' || !Number.isFinite(value)) return 0;
  return Math.trunc(value);
}

/**
 * getCacheWriteSummaries extracts the cache-write token totals of a log.
 * @param metadata - Metadata of the log; older logs omit lifetimes that did not exist yet.
 * @returns The token count per cache lifetime, zero when nothing was recorded.
 */
export function getCacheWriteSummaries(metadata?: LogMetadata): CacheWriteSummary {
  const details = metadata?.cache_write_tokens;
  return {
    fiveMinute: coerceTokenCount(details?.ephemeral_5m),
    oneHour: coerceTokenCount(details?.ephemeral_1h),
    twelveHour: coerceTokenCount(details?.ephemeral_12h),
  };
}

/**
 * getProcessingSummary extracts the billed processing tier and its price multiplier.
 * @param metadata - Metadata of the log.
 * @returns The recorded facts; each is absent when the log does not carry a usable value.
 */
export function getProcessingSummary(metadata?: LogMetadata): ProcessingSummary {
  const tier = metadata?.service_tier;
  const multiplier = metadata?.processing_multiplier;
  const summary: ProcessingSummary = {};
  if (typeof tier === 'string' && tier.trim() !== '') summary.serviceTier = tier.trim();
  if (typeof multiplier === 'number' && Number.isFinite(multiplier) && multiplier > 0) summary.multiplier = multiplier;
  return summary;
}
