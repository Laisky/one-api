import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';

import { expect } from 'vitest';

/**
 * OtherOverrideCase is one entry of the shared Go/frontend contract fixture
 * (test/testdata/channel_other_override_cases.json). Editors only ever see `served_config`, the
 * canonical config text GET /api/channel/:id returns for the raw `stored.config`.
 */
export interface OtherOverrideCase {
  name: string;
  type: number;
  override_key: string;
  stored: { other: string; config: string };
  served_config: string;
  displayed: string;
  edit: string | null;
  payload: { other: string; override: string | null };
  effective: string;
}

const fixturePath = resolve(__dirname, '../../../../../../test/testdata/channel_other_override_cases.json');

/** otherOverrideCases lists every case of the shared contract fixture in file order. */
export const otherOverrideCases: OtherOverrideCase[] = (JSON.parse(readFileSync(fixturePath, 'utf8')) as { cases: OtherOverrideCase[] })
  .cases;

/**
 * parseServedConfig parses served config text as the editor does. It takes the text and returns the
 * parsed object, or null when the text is not a JSON object (the editor then keeps its defaults).
 */
export const parseServedConfig = (text: string): Record<string, unknown> | null => {
  try {
    const parsed: unknown = JSON.parse(text);
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? (parsed as Record<string, unknown>) : null;
  } catch {
    return null;
  }
};

/**
 * expectSubmittedConfig asserts a submitted config against a fixture case: the override key holds
 * `payload.override` (absent when null), no other spelling of that key is sent, and every other
 * member of the served config round-trips unchanged. It takes the case and the submitted config.
 */
export const expectSubmittedConfig = (testCase: OtherOverrideCase, config: Record<string, unknown>): void => {
  const key = testCase.override_key;
  if (testCase.payload.override === null) expect(config).not.toHaveProperty(key);
  else expect(config[key]).toBe(testCase.payload.override);
  expect(Object.keys(config).filter((name) => name !== key && name.toLowerCase() === key)).toEqual([]);
  for (const [name, value] of Object.entries(parseServedConfig(testCase.served_config) ?? {})) {
    if (name !== key) expect(config[name]).toEqual(value);
  }
};
