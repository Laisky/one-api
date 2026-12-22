/**
 * formatCompactNumber renders a factor or rate without floating-point noise.
 * @param value - Finite number to render.
 * @returns The number with at most four decimals and no trailing zeros.
 */
export function formatCompactNumber(value: number): string {
  return parseFloat(value.toFixed(4)).toString();
}
