/** TrFn translates a key under the model-detail namespace with an English fallback. */
export type TrFn = (key: string, defaultValue: string, options?: Record<string, unknown>) => string;

/**
 * formatUsd renders a per-1M-token USD price with precision that scales with magnitude.
 * @param price - USD amount to render.
 * @returns The formatted dollar string; zero renders as "$0".
 */
export function formatUsd(price: number): string {
  if (price === 0) return '$0';
  if (price < 0.001) return `$${parseFloat(price.toFixed(6))}`;
  if (price < 1) return `$${parseFloat(price.toFixed(4))}`;
  // A multiplied price such as $6.875 must not be rounded to cents; whole cents keep two decimals.
  return `$${price.toFixed(4).replace(/0{1,2}$/, '')}`;
}

/**
 * formatUsdRaw renders a flat (per unit) USD price, keeping small fractional amounts readable.
 * @param price - USD amount to render.
 * @returns The formatted dollar string; zero renders as "$0" because a present zero tariff is free.
 */
export function formatUsdRaw(price: number): string {
  if (price === 0) return '$0';
  if (price < 0.0001) return `$${parseFloat(price.toFixed(6))}`;
  if (price < 0.01) return `$${parseFloat(price.toFixed(4))}`;
  return `$${price.toFixed(2)}`;
}

/**
 * formatUsdForTokens renders a token price, using the translated "Free" label for zero.
 * @param price - USD amount per 1M tokens.
 * @param tr - Translation function for the model-detail namespace.
 * @returns The formatted price or the localized free label.
 */
export function formatUsdForTokens(price: number, tr: TrFn): string {
  if (price === 0) return tr('free', 'Free');
  return formatUsd(price);
}

/**
 * formatInstant renders an instant in the viewer's locale and time zone.
 * @param value - RFC 3339 instant from the server.
 * @param locale - Active UI locale.
 * @param timeZone - IANA time zone; the browser's own when omitted.
 * @returns The localized date and time with its zone, or the server's text when it is not a date.
 */
export function formatInstant(value: string, locale: string, timeZone?: string): string {
  const instant = new Date(value);
  if (Number.isNaN(instant.getTime())) return value;
  return new Intl.DateTimeFormat(locale || undefined, {
    year: 'numeric',
    month: 'long',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
    timeZoneName: 'short',
    timeZone,
  }).format(instant);
}
