import assert from 'node:assert/strict';
import { test } from 'node:test';
import { validateModelConfigs } from './editChannelConfig.js';

/** validate checks one model_configs entry through the editor's real validator. */
const validate = (entry) => validateModelConfigs(JSON.stringify({ m: entry }));

/** windowed wraps an overlay in a valid time window. */
const windowed = (overlay) => ({ time_windows: [{ ranges: [{ start: '00:00', end: '08:00' }], overlay }] });

for (const [name, entry] of [
    ['an entry that only prices 12-hour cache writes', { cache_write_12h_ratio: 10 }],
    ['an entry that only prices a processing tier', { service_tiers: { flex: { multiplier: 0.5 } } }],
    ['every processing-price key', {
        ratio: 4,
        cache_write_12h_ratio: 10,
        tiers: [{ ratio: 8, cache_write_12h_ratio: 20, input_token_threshold: 272001 }],
        service_tiers: {
            priority: { multiplier: 2, cached_input_multiplier: 1.5, context_cached_input_multiplier: 1.75, context_tiers_unpriced: true },
            ultrafast: { multiplier: 3, changes_at: '2027-03-01T08:00:00Z', changed_multiplier: 6 },
        },
    }],
    ['a time-window overlay', windowed({ cache_write_12h_ratio: 5, service_tiers: { flex: { multiplier: 0.5 } } })],
    ['the prices that already existed', { ratio: 1, cache_write_5m_ratio: 1.25, cache_write_1h_ratio: 2 }],
]) {
    test(`accepts ${name}`, () => {
        assert.deepEqual(validate(entry), { valid: true });
    });
}

for (const [entry, field] of [
    [{ cache_write_12h_ratio: -1 }, 'cache_write_12h_ratio'],
    [{ cache_write_12h_ratio: '10' }, 'cache_write_12h_ratio'],
    [{ tiers: [{ cache_write_12h_ratio: -1 }] }, 'tiers[0].cache_write_12h_ratio'],
    [{ service_tiers: [] }, 'service_tiers'],
    [{ service_tiers: { flex: 0.5 } }, 'service_tiers.flex'],
    [{ service_tiers: { flex: { multiplier: 0 } } }, 'service_tiers.flex.multiplier'],
    [{ service_tiers: { flex: { multiplier: 1, cached_input_multiplier: 'x' } } }, 'service_tiers.flex.cached_input_multiplier'],
    [{ service_tiers: { flex: { multiplier: 1, context_tiers_unpriced: 1 } } }, 'service_tiers.flex.context_tiers_unpriced'],
    [{ service_tiers: { flex: { multiplier: 1, changes_at: 'soon', changed_multiplier: 2 } } }, 'service_tiers.flex.changes_at'],
    [{ service_tiers: { flex: { multiplier: 1, changed_multiplier: 2 } } }, 'service_tiers.flex.changes_at'],
    [{ service_tiers: { flex: { multiplier: 1, changes_at: '2027-03-01T08:00:00Z' } } }, 'service_tiers.flex.changed_multiplier'],
    [windowed({ service_tiers: { flex: { multiplier: -1 } } }), 'time_windows[0].overlay.service_tiers.flex.multiplier'],
]) {
    test(`rejects ${JSON.stringify(entry)}`, () => {
        const result = validate(entry);
        assert.equal(result.valid, false);
        assert.ok(result.error.startsWith(`Model "m": ${field} must be `), result.error);
    });
}
