import type { EmbeddingPricingData } from './ModelPricingModal';
import { formatUsd, formatUsdRaw, type TrFn } from './pricing-format';

/** TierEmbeddingPriceItem is one labelled embedding price in a tier row. */
export interface TierEmbeddingPriceItem {
  key: string;
  label: string;
  value: string;
}

const TOKEN_MODALITIES: { field: keyof EmbeddingPricingData; key: string; fallback: string }[] = [
  { field: 'text_token_price', key: 'text', fallback: 'Text' },
  { field: 'image_token_price', key: 'image', fallback: 'Image' },
  { field: 'audio_token_price', key: 'audio', fallback: 'Audio' },
  { field: 'video_token_price', key: 'video', fallback: 'Video' },
  { field: 'document_token_price', key: 'document', fallback: 'Document' },
];

const PER_UNIT_PRICES: { field: keyof EmbeddingPricingData; key: string; fallback: string }[] = [
  { field: 'usd_per_image', key: 'per_image_unit', fallback: 'Per Image' },
  { field: 'usd_per_audio_second', key: 'per_audio_sec', fallback: 'Per Audio Sec' },
  { field: 'usd_per_video_frame', key: 'per_video_frame', fallback: 'Per Video Frame' },
  { field: 'usd_per_document_page', key: 'per_doc_page', fallback: 'Per Doc Page' },
];

/**
 * mergeEmbeddingPricing overlays the positive prices of a sparse embedding overlay onto a base block,
 * the way billing merges a time window's embedding overlay.
 * @param base - The inherited embedding block, if any.
 * @param overlay - The sparse overlay, if any.
 * @returns The merged block, or undefined when neither block exists.
 */
export function mergeEmbeddingPricing(
  base: EmbeddingPricingData | undefined,
  overlay: EmbeddingPricingData | undefined
): EmbeddingPricingData | undefined {
  if (!overlay) return base;
  if (!base) return overlay;
  const merged: EmbeddingPricingData = { ...base };
  for (const { field } of [...TOKEN_MODALITIES, ...PER_UNIT_PRICES]) {
    const value = overlay[field];
    if (value !== undefined && value !== 0) merged[field] = value;
  }
  return merged;
}

/**
 * tierEmbeddingPriceItems lists the embedding prices a tier row shows: every priced token modality
 * (per 1M tokens) and each per-unit price that differs from the reference block, because tiers
 * normally reprice token modalities only.
 * @param pricing - The complete embedding block billing applies at the tier.
 * @param reference - The block that applies below the first tier; per-unit prices equal to it are omitted.
 * @param tr - Translation function for the model-detail namespace.
 * @returns The labelled, formatted prices in display order.
 */
export function tierEmbeddingPriceItems(
  pricing: EmbeddingPricingData | undefined,
  reference: EmbeddingPricingData | undefined,
  tr: TrFn
): TierEmbeddingPriceItem[] {
  if (!pricing) return [];
  const items: TierEmbeddingPriceItem[] = [];
  for (const { field, key, fallback } of TOKEN_MODALITIES) {
    const value = pricing[field];
    if (value !== undefined && value > 0) items.push({ key, label: tr(key, fallback), value: formatUsd(value) });
  }
  for (const { field, key, fallback } of PER_UNIT_PRICES) {
    const value = pricing[field];
    if (value !== undefined && value > 0 && value !== reference?.[field]) {
      items.push({ key, label: tr(key, fallback), value: formatUsdRaw(value) });
    }
  }
  return items;
}
