import { describe, expect, it } from 'vitest';

import { buildChannelSubmitPayload, CONFIG_OVERRIDES_OF_OTHER } from '../helpers';
import {
  applyOtherFieldEdit,
  effectiveOtherValue,
  OTHER_OVERRIDE_KEY_BY_TYPE,
  otherOverrideKeyFor,
  readOtherOverride,
  removeOtherOverrides,
  snapshotStoredOther,
} from '../otherOverride';
import type { ChannelForm } from '../schemas';
import { expectSubmittedConfig, otherOverrideCases, parseServedConfig } from './otherOverrideFixture';

/** baseForm returns a validated channel form for the payload builder. */
const baseForm = (overrides: Partial<ChannelForm>): ChannelForm =>
  ({
    name: 'Channel',
    type: 1,
    key: '',
    base_url: '',
    other: '',
    models: ['gpt-4o'],
    hidden_models: [],
    model_mapping: '',
    model_configs: '',
    tooling: '',
    system_prompt: '',
    groups: ['default'],
    priority: 0,
    weight: 0,
    ratelimit: 0,
    config: { auth_type: 'personal_access_token', api_format: 'chat_completion' },
    inference_profile_arn_map: '',
    ...overrides,
  }) as ChannelForm;

describe('OTHER_OVERRIDE_KEY_BY_TYPE', () => {
  it('mirrors the relay precedence table, including Gemini which has no editor field', () => {
    expect(OTHER_OVERRIDE_KEY_BY_TYPE).toEqual({ 3: 'api_version', 17: 'plugin', 18: 'api_version', 21: 'library_id', 24: 'api_version' });
    expect(otherOverrideKeyFor(1)).toBeNull();
    expect(otherOverrideKeyFor(null)).toBeNull();
    expect([...CONFIG_OVERRIDES_OF_OTHER].sort()).toEqual(['api_version', 'library_id', 'plugin']);
  });

  it('agrees with the shared fixture about each case override key', () => {
    for (const testCase of otherOverrideCases) {
      expect(otherOverrideKeyFor(testCase.type)).toBe(testCase.override_key);
    }
  });
});

describe('effectiveOtherValue and readOtherOverride', () => {
  it('read the canonical key the backend serves and ignore values the relay would not use', () => {
    expect(readOtherOverride(3, { api_version: '2024-10-21' })).toBe('2024-10-21');
    expect(readOtherOverride(17, { plugin: 'p' })).toBe('p');
    expect(readOtherOverride(21, { library_id: 'l' })).toBe('l');
    expect(readOtherOverride(17, { plugin: 7 })).toBe('');
    expect(readOtherOverride(3, { api_version: null })).toBe('');
    expect(readOtherOverride(3, null)).toBe('');
  });

  it('prefer a non-empty override and fall back to other like the relay', () => {
    expect(effectiveOtherValue(3, '2024-02-01', { api_version: '2024-10-21' })).toBe('2024-10-21');
    expect(effectiveOtherValue(3, '2024-02-01', { api_version: '' })).toBe('2024-02-01');
    expect(effectiveOtherValue(3, '2024-02-01', { library_id: 'ignored' })).toBe('2024-02-01');
    expect(effectiveOtherValue(1, 'legacy', { api_version: 'not-for-openai' })).toBe('legacy');
    expect(effectiveOtherValue(24, '', { api_version: 'v1beta' })).toBe('v1beta');
    expect(effectiveOtherValue(3, undefined, null)).toBe('');
  });

  it.each(otherOverrideCases.map((testCase) => [testCase.name, testCase] as const))(
    '%s: displays the fixture value from the served config',
    (_name, testCase) => {
      expect(effectiveOtherValue(testCase.type, testCase.stored.other, parseServedConfig(testCase.served_config))).toBe(testCase.displayed);
    }
  );
});

describe('applyOtherFieldEdit', () => {
  it.each(otherOverrideCases.map((testCase) => [testCase.name, testCase] as const))(
    '%s: produces the fixture payload and effective value',
    (_name, testCase) => {
      // The editor edits the parsed served config, or its defaults when the text is malformed.
      const config = parseServedConfig(testCase.served_config) ?? {};
      const stored = snapshotStoredOther(testCase.type, testCase.stored.other, config);
      const formOther = testCase.edit ?? testCase.displayed;

      const result = applyOtherFieldEdit(stored, testCase.type, formOther, config);

      expect(result.other).toBe(testCase.payload.other);
      expectSubmittedConfig(testCase, result.config);
      expect(effectiveOtherValue(testCase.type, result.other, result.config)).toBe(testCase.effective);
      // The input config is never mutated.
      expect(config).toEqual(parseServedConfig(testCase.served_config) ?? {});
    }
  );

  it('keeps an empty stored override member that does not apply', () => {
    const config = { api_version: '' };
    const binding = snapshotStoredOther(3, 'legacy', config);
    expect(binding).toEqual({ type: 3, other: 'legacy', override: '' });
    expect(applyOtherFieldEdit(binding, 3, 'legacy', config)).toEqual({ other: 'legacy', config: { api_version: '' } });
    expect(applyOtherFieldEdit(binding, 3, 'typed', config)).toEqual({ other: 'typed', config: { api_version: '' } });
  });

  it('updates the override in place and resends a value it cannot use unchanged', () => {
    const config = { kept: 1, api_version: 'win', after: true };
    const edited = applyOtherFieldEdit(snapshotStoredOther(3, '', config), 3, 'next', config);
    expect(Object.entries(edited.config)).toEqual([
      ['kept', 1],
      ['api_version', 'next'],
      ['after', true],
    ]);
    const untouched = { api_version: 5, kept: 1 };
    expect(applyOtherFieldEdit(snapshotStoredOther(3, 'legacy', untouched), 3, 'legacy', untouched).config).toEqual(untouched);
  });

  it('removes every override key', () => {
    const config = { kept: 1, api_version: 'a', plugin: 'b', library_id: 'c', APIVERSION: 'unrelated' };
    expect(removeOtherOverrides(config)).toEqual({ kept: 1, APIVERSION: 'unrelated' });
    expect(config).toHaveProperty('api_version', 'a');
  });

  it('passes form values through when creating or after a channel type change', () => {
    expect(applyOtherFieldEdit(null, 3, 'typed', { api_version: 'x' })).toEqual({ other: 'typed', config: { api_version: 'x' } });
    const stored = snapshotStoredOther(3, 'legacy', { api_version: 'override' });
    expect(applyOtherFieldEdit(stored, 17, '', {})).toEqual({ other: '', config: {} });
  });

  it('restores a stored override the form lost while the field still shows it', () => {
    const stored = snapshotStoredOther(3, 'legacy', { api_version: 'override' });
    expect(applyOtherFieldEdit(stored, 3, 'override', {})).toEqual({ other: 'legacy', config: { api_version: 'override' } });
  });

  it('never creates an override for a channel that stored none, but keeps one the form gained in step', () => {
    const stored = snapshotStoredOther(18, 'v3.1', {});
    expect(applyOtherFieldEdit(stored, 18, 'v3.5', {})).toEqual({ other: 'v3.5', config: {} });
    expect(applyOtherFieldEdit(stored, 18, 'v3.5', { api_version: '' })).toEqual({ other: 'v3.5', config: { api_version: '' } });
    expect(applyOtherFieldEdit(stored, 18, 'v3.5', { api_version: 'typed' })).toEqual({ other: 'v3.5', config: { api_version: 'v3.5' } });
    expect(applyOtherFieldEdit(stored, 18, '', { api_version: 'typed' })).toEqual({ other: '', config: {} });
  });

  it('resends a Gemini override untouched because no editor field changes other', () => {
    const stored = snapshotStoredOther(24, 'v1', { api_version: 'v1beta' });
    expect(applyOtherFieldEdit(stored, 24, 'v1beta', { api_version: 'v1beta' })).toEqual({
      other: 'v1',
      config: { api_version: 'v1beta' },
    });
  });
});

describe('buildChannelSubmitPayload other binding', () => {
  const opts = { isEdit: true, watchConfig: { auth_type: 'personal_access_token', api_format: 'chat_completion' as const } };

  it('does not inject the Azure default when a typed api_version override supplies the version', () => {
    const config = { auth_type: 'personal_access_token', api_format: 'chat_completion' as const, api_version: '2024-10-21' };
    const payload = buildChannelSubmitPayload(baseForm({ type: 3, other: '2024-10-21', config }), {
      ...opts,
      watchType: 3,
      storedOther: snapshotStoredOther(3, '', config),
    });
    expect(payload.other).toBe('');
    expect(JSON.parse(payload.config).api_version).toBe('2024-10-21');
  });

  it('injects the Azure default once an edit clears the override', () => {
    const config = { auth_type: 'personal_access_token', api_format: 'chat_completion' as const, api_version: '2024-10-21' };
    const payload = buildChannelSubmitPayload(baseForm({ type: 3, other: '', config }), {
      ...opts,
      watchType: 3,
      storedOther: snapshotStoredOther(3, '', config),
    });
    expect(payload.other).toBe('2024-03-01-preview');
    expect(JSON.parse(payload.config)).not.toHaveProperty('api_version');
  });

  it('keeps the legacy behavior when no binding is supplied', () => {
    const payload = buildChannelSubmitPayload(baseForm({ type: 17, other: 'plugin-x' }), { ...opts, watchType: 17 });
    expect(payload.other).toBe('plugin-x');
    expect(JSON.parse(payload.config)).not.toHaveProperty('plugin');
  });
});
