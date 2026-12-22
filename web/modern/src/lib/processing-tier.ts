/** ProcessingTierTranslator resolves a key of the `models.detail` namespace with an English fallback. */
export type ProcessingTierTranslator = (key: string, defaultValue: string) => string;

interface ProcessingTierDescription {
  /** Key under `models.detail` of the tier's product name. */
  labelKey: string;
  /** English fallback of the product name. */
  label: string;
  /** Request parameters that select the tier, as a client writes them in a JSON body. */
  requestParameters: readonly string[];
}

/**
 * PROCESSING_TIERS describes the provider processing tiers with a known product name. Its keys are
 * the canonical billing names the server reports: OpenAI sells `priority` as Fast and accepts both
 * request values, and `speed:fast` is the fast inference speed of Claude models.
 */
const PROCESSING_TIERS: ReadonlyMap<string, ProcessingTierDescription> = new Map([
  [
    'priority',
    {
      labelKey: 'processing_tier_priority',
      label: 'Fast (priority)',
      requestParameters: ['"service_tier": "fast"', '"service_tier": "priority"'],
    },
  ],
  ['ultrafast', { labelKey: 'processing_tier_ultrafast', label: 'Ultrafast', requestParameters: ['"service_tier": "ultrafast"'] }],
  ['flex', { labelKey: 'processing_tier_flex', label: 'Flex', requestParameters: ['"service_tier": "flex"'] }],
  ['speed:fast', { labelKey: 'processing_tier_speed_fast', label: 'Fast mode', requestParameters: ['"speed": "fast"'] }],
]);

/**
 * processingTierLabel names a processing tier for display.
 * @param tier - Canonical tier name reported by the server.
 * @param tr - Translator of the `models.detail` namespace.
 * @returns The localized product name, or the server's name for a tier this client does not know.
 */
export function processingTierLabel(tier: string, tr: ProcessingTierTranslator): string {
  const known = PROCESSING_TIERS.get(tier);
  return known ? tr(known.labelKey, known.label) : tier;
}

/**
 * processingTierRequestParameters lists the request parameters that select a processing tier.
 * @param tier - Canonical tier name reported by the server.
 * @returns The JSON parameters, or an empty list for a tier this client does not know.
 */
export function processingTierRequestParameters(tier: string): readonly string[] {
  return PROCESSING_TIERS.get(tier)?.requestParameters ?? [];
}
