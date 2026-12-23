import { Badge } from '@/components/ui/badge';
import type { EmbeddingPricingData, TierData, TokenPriceData } from './ModelPricingModal';
import { formatUsd, type TrFn } from './pricing-format';
import { formatTierThreshold } from './tier-threshold';
import { TierEmbeddingPrices } from './TierEmbeddingPrices';

type CachePriceField = 'cached_input_price' | 'cache_write_5m_price' | 'cache_write_1h_price' | 'cache_write_12h_price';

/** CACHE_COLUMNS lists the optional cache price columns in display order. */
const CACHE_COLUMNS: readonly { field: CachePriceField; labelKey: string; label: string }[] = [
  { field: 'cached_input_price', labelKey: 'cached_read', label: 'Cache Read' },
  { field: 'cache_write_5m_price', labelKey: 'cache_write_5m', label: '5-min Cache Write' },
  { field: 'cache_write_1h_price', labelKey: 'cache_write_1h', label: '1-hour Cache Write' },
  { field: 'cache_write_12h_price', labelKey: 'cache_write_12h', label: '12-hour Cache Write' },
];

/**
 * TierPriceTable renders the token prices of one tariff by context threshold: a base row and one row
 * per tier. Every price is the server's; the table never derives one.
 * Parameters: base holds the prices below the first threshold and tiers the rows above it; caption
 * names the table for assistive technology; showBaseCachePrices adds a cache column when only the
 * base row prices it, for tables that are the sole place listing those prices; estimatedTiers marks
 * the threshold rows as estimates; tr translates labels.
 * Returns: the scrollable table. Optional columns appear only when a row prices them.
 */
export function TierPriceTable({
  base,
  tiers,
  caption,
  showBaseCachePrices = false,
  estimatedTiers = false,
  tr,
}: {
  base: TokenPriceData & { embedding_pricing?: EmbeddingPricingData };
  tiers?: TierData[];
  caption: string;
  showBaseCachePrices?: boolean;
  estimatedTiers?: boolean;
  tr: TrFn;
}) {
  const rows = tiers ?? [];
  const cacheColumns = CACHE_COLUMNS.filter(
    ({ field }) => rows.some((row) => (row[field] ?? 0) > 0) || (showBaseCachePrices && hasOwnCachePrice(base, field))
  );
  // Tiers can reprice embedding modalities above their thresholds; each row then carries its complete block.
  const tiersHaveEmbedding = rows.some((tier) => tier.embedding_pricing);

  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <caption className="sr-only">{caption}</caption>
        <thead>
          <tr className="border-b text-muted-foreground">
            <th scope="col" className="py-2 pr-3 text-left font-medium">
              {tr('tier_threshold', 'Threshold')}
            </th>
            <th scope="col" className="px-3 py-2 text-left font-medium">
              {tr('input', 'Input')}
            </th>
            <th scope="col" className="px-3 py-2 text-left font-medium">
              {tr('output', 'Output')}
            </th>
            {cacheColumns.map((column) => (
              <th key={column.field} scope="col" className="px-3 py-2 text-left font-medium">
                {tr(column.labelKey, column.label)}
              </th>
            ))}
            {tiersHaveEmbedding && (
              <th scope="col" className="py-2 pl-3 text-left font-medium">
                {tr('tier_embedding', 'Embedding')}
              </th>
            )}
          </tr>
        </thead>
        <tbody>
          <tr className="border-b border-dashed last:border-0">
            <th scope="row" className="py-2 pr-3 text-left font-normal">
              <Badge variant="secondary" className="text-xs">
                {tr('base_tier', 'Base')}
              </Badge>
            </th>
            <td className="px-3 py-2 font-mono text-sm">{formatUsd(base.input_price)}</td>
            <td className="px-3 py-2 font-mono text-sm">{formatUsd(base.output_price)}</td>
            {cacheColumns.map(({ field }) => (
              <td key={field} className="px-3 py-2 font-mono text-sm">
                {/* Cache reads without their own price are billed at the input price. */}
                {field === 'cached_input_price' ? formatUsd(base.cached_input_price ?? base.input_price) : formatOptionalPrice(base[field])}
              </td>
            ))}
            {tiersHaveEmbedding && (
              <td className="py-2 pl-3 font-mono text-sm">
                <TierEmbeddingPrices pricing={base.embedding_pricing} reference={base.embedding_pricing} tr={tr} />
              </td>
            )}
          </tr>
          {rows.map((tier, index) => (
            <tr key={index} className="border-b border-dashed last:border-0">
              <th scope="row" className="py-2 pr-3 text-left font-normal">
                <Badge variant="outline" className="text-xs">
                  {formatTierThreshold(tier, tr('input', 'Input'), tr('output', 'Output'))}
                </Badge>
                {estimatedTiers && <span className="ml-1.5 text-xs text-warning">{tr('estimated_price', 'Estimate')}</span>}
              </th>
              <td className="px-3 py-2 font-mono text-sm">{formatUsd(tier.input_price)}</td>
              <td className="px-3 py-2 font-mono text-sm">{formatUsd(tier.output_price)}</td>
              {cacheColumns.map(({ field }) => (
                <td key={field} className="px-3 py-2 font-mono text-sm">
                  {formatOptionalPrice(tier[field])}
                </td>
              ))}
              {tiersHaveEmbedding && (
                <td className="py-2 pl-3 font-mono text-sm">
                  <TierEmbeddingPrices pricing={tier.embedding_pricing} reference={base.embedding_pricing} tr={tr} />
                </td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

/**
 * hasOwnCachePrice reports whether the base row prices a cache dimension of its own.
 * Parameters: base holds the base prices and field names the cache price.
 * Returns: true for a cache read that differs from the input price or a priced cache write.
 */
function hasOwnCachePrice(base: TokenPriceData, field: CachePriceField): boolean {
  if (field === 'cached_input_price') {
    return base.cached_input_price !== undefined && base.cached_input_price !== base.input_price;
  }
  return (base[field] ?? 0) > 0;
}

/**
 * formatOptionalPrice renders a cache price that a row may not have.
 * Parameters: price is the USD price per 1M tokens; absent or zero means unpriced, never free.
 * Returns: the formatted price, or a dash when the row does not price it.
 */
function formatOptionalPrice(price: number | undefined): string {
  return price ? formatUsd(price) : '-';
}
