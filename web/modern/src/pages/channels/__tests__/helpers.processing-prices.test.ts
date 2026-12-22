import { describe, expect, it } from 'vitest';

import en from '@/i18n/locales/en/management.json';
import es from '@/i18n/locales/es/management.json';
import fr from '@/i18n/locales/fr/management.json';
import ja from '@/i18n/locales/ja/management.json';
import zh from '@/i18n/locales/zh/management.json';
import { buildChannelSubmitPayload, MODEL_CONFIG_RECOGNIZED_KEYS, validateModelConfigs } from '../helpers';
import type { ChannelForm } from '../schemas';

/** processingEntry returns a model_configs entry that uses every processing-price key in every place it is allowed. */
function processingEntry() {
  const serviceTiers = {
    fast: { multiplier: 2, cached_input_multiplier: 1.5, context_cached_input_multiplier: 1.75, context_tiers_unpriced: true },
    ultrafast: { multiplier: 3, changes_at: '2027-03-01T08:00:00Z', changed_multiplier: 6 },
    'speed:fast': { multiplier: 2 },
  };
  return {
    ratio: 4,
    cache_write_12h_ratio: 10,
    tiers: [{ ratio: 8, cache_write_12h_ratio: 20, input_token_threshold: 272001 }],
    service_tiers: serviceTiers,
    time_windows: [
      {
        ranges: [{ start: '00:00', end: '08:00' }],
        overlay: {
          cache_write_12h_ratio: 5,
          tiers: [{ ratio: 4, cache_write_12h_ratio: 9 }],
          service_tiers: { flex: { multiplier: 0.5 } },
        },
      },
    ],
  };
}

describe('model_configs processing prices', () => {
  it('accepts every key the backend accepts, including an entry that carries only one of them', () => {
    expect(MODEL_CONFIG_RECOGNIZED_KEYS.has('cache_write_12h_ratio')).toBe(true);
    expect(MODEL_CONFIG_RECOGNIZED_KEYS.has('service_tiers')).toBe(true);
    for (const entry of [
      processingEntry(),
      { cache_write_12h_ratio: 10 },
      { cache_write_12h_ratio: 0 },
      { service_tiers: { flex: { multiplier: 0.5 } } },
      { service_tiers: { flex: { multiplier: 0.5, cached_input_multiplier: 0, changes_at: '', changed_multiplier: 0 } } },
      { service_tiers: { flex: { multiplier: 0.5, changes_at: '2027-03-01T00:00:00.5-08:00', changed_multiplier: 1 } } },
    ]) {
      expect(validateModelConfigs(JSON.stringify({ m: entry })), JSON.stringify(entry)).toEqual({ valid: true });
    }
  });

  it('submits the keys unchanged from JSONC input', () => {
    const entry = processingEntry();
    const form = {
      name: 'Channel',
      type: 1,
      models: ['gpt-6.2-astra'],
      groups: ['default'],
      config: {},
      model_configs: `// prices\n${JSON.stringify({ 'gpt-6.2-astra': entry })}`,
    } as unknown as ChannelForm;
    const payload = buildChannelSubmitPayload(form, { isEdit: true, watchType: 1, watchConfig: form.config });
    expect(JSON.parse(payload.model_configs)).toEqual({ 'gpt-6.2-astra': entry });
  });

  it.each([
    [{ cache_write_12h_ratio: -1 }, 'cache_write_12h_ratio', 'non_negative'],
    [{ cache_write_12h_ratio: '10' }, 'cache_write_12h_ratio', 'non_negative'],
    [{ tiers: [{ ratio: 1 }, { cache_write_12h_ratio: -2 }] }, 'tiers[1].cache_write_12h_ratio', 'non_negative'],
    [{ service_tiers: [] }, 'service_tiers', 'object'],
    [{ service_tiers: { flex: 0.5 } }, 'service_tiers.flex', 'object'],
    [{ service_tiers: { flex: {} } }, 'service_tiers.flex.multiplier', 'positive'],
    [{ service_tiers: { flex: { multiplier: 0 } } }, 'service_tiers.flex.multiplier', 'positive'],
    [{ service_tiers: { flex: { multiplier: '0.5' } } }, 'service_tiers.flex.multiplier', 'positive'],
    [
      { service_tiers: { flex: { multiplier: 1, cached_input_multiplier: -1 } } },
      'service_tiers.flex.cached_input_multiplier',
      'non_negative',
    ],
    [
      { service_tiers: { flex: { multiplier: 1, context_cached_input_multiplier: 'x' } } },
      'service_tiers.flex.context_cached_input_multiplier',
      'non_negative',
    ],
    [{ service_tiers: { flex: { multiplier: 1, context_tiers_unpriced: 1 } } }, 'service_tiers.flex.context_tiers_unpriced', 'boolean'],
    [
      { service_tiers: { flex: { multiplier: 1, changes_at: '2027-03-01', changed_multiplier: 2 } } },
      'service_tiers.flex.changes_at',
      'time',
    ],
    [{ service_tiers: { flex: { multiplier: 1, changed_multiplier: 2 } } }, 'service_tiers.flex.changes_at', 'time'],
    [
      { service_tiers: { flex: { multiplier: 1, changes_at: '2027-03-01T08:00:00Z' } } },
      'service_tiers.flex.changed_multiplier',
      'positive',
    ],
    [
      { time_windows: [{ ranges: [{ start: '00:00', end: '08:00' }], overlay: { service_tiers: { flex: { multiplier: -1 } } } }] },
      'time_windows[0].overlay.service_tiers.flex.multiplier',
      'positive',
    ],
    [
      { time_windows: [{ ranges: [{ start: '00:00', end: '08:00' }], overlay: { cache_write_12h_ratio: null } }] },
      'time_windows[0].overlay.cache_write_12h_ratio',
      'non_negative',
    ],
  ])('rejects %j and names the field', (entry, field, requirement) => {
    const result = validateModelConfigs(JSON.stringify({ m: entry }));
    expect(result.valid).toBe(false);
    expect(result.errorKey).toBe(`validation.model_configs_field_${requirement}`);
    expect(result.errorParams).toEqual({ model: 'm', field });
    expect(result.error).toContain(field);
  });

  it('ships every rejection message in all locales, with the English text matching the fallback', () => {
    const entries: Record<string, unknown> = {
      boolean: { service_tiers: { flex: { multiplier: 1, context_tiers_unpriced: 'yes' } } },
      non_negative: { cache_write_12h_ratio: -1 },
      object: { service_tiers: 1 },
      positive: { service_tiers: { flex: { multiplier: 0 } } },
      time: { service_tiers: { flex: { multiplier: 1, changes_at: 'soon' } } },
    };
    for (const [requirement, entry] of Object.entries(entries)) {
      const result = validateModelConfigs(JSON.stringify({ m: entry }));
      const key = `model_configs_field_${requirement}`;
      expect(result.errorKey).toBe(`validation.${key}`);
      for (const locale of [en, es, fr, ja, zh]) {
        const message = (locale.channels.edit.validation as Record<string, string>)[key];
        expect(message).toContain('{{model}}');
        expect(message).toContain('{{field}}');
      }
      const english = (en.channels.edit.validation as Record<string, string>)[key];
      expect(english.replace('{{model}}', 'm').replace('{{field}}', result.errorParams!.field)).toBe(result.error);
    }
  });
});
