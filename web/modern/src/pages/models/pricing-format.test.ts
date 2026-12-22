import { describe, expect, it } from 'vitest';

import { formatInstant, formatUsd } from './pricing-format';

describe('formatUsd', () => {
  it.each([
    [0, '$0'],
    [0.0001, '$0.0001'],
    [0.05, '$0.05'],
    [4, '$4.00'],
    [12.5, '$12.50'],
    [31.25, '$31.25'],
    [120, '$120.00'],
  ])('renders %d as %s', (price, text) => {
    expect(formatUsd(price)).toBe(text);
  });

  it.each([
    [15.625, '$15.625'],
    [6.25 * 1.1, '$6.875'],
    [1.25 * 1.1, '$1.375'],
    [2 * 1.1, '$2.20'],
  ])('keeps the sub-cent digits that a multiplied price of %d bills', (price, text) => {
    expect(formatUsd(price)).toBe(text);
  });
});

describe('formatInstant', () => {
  const instant = '2027-03-01T08:00:00Z';

  it('renders the date in the requested locale and names the time zone', () => {
    expect(formatInstant(instant, 'en', 'UTC')).toMatch(/^March 1, 2027.*8:00\sAM UTC$/);
    expect(formatInstant(instant, 'fr', 'UTC')).toMatch(/1 mars 2027.*08:00 UTC/);
    expect(formatInstant(instant, 'zh', 'UTC')).toContain('2027年3月1日');
  });

  it('converts to the viewer time zone', () => {
    expect(formatInstant(instant, 'en', 'America/Los_Angeles')).toMatch(/^March 1, 2027.*12:00\sAM PST$/);
  });

  it('keeps the server text when it is not a date', () => {
    expect(formatInstant('next spring', 'en')).toBe('next spring');
  });
});
