import type { ModelConfigsValidationResult } from './helpers';

/** FIELD_REQUIREMENTS maps each requirement to its English wording; the key also ends its locale key. */
const FIELD_REQUIREMENTS = {
  boolean: 'must be true or false',
  non_negative: 'must be a non-negative number',
  object: 'must be an object',
  positive: 'must be a positive number',
  time: 'must be a time such as 2027-03-01T08:00:00Z',
} as const;

type FieldRequirement = keyof typeof FIELD_REQUIREMENTS;

/** FieldProblem names an invalid field by its JSON path and states what it must be. */
interface FieldProblem {
  field: string;
  requirement: FieldRequirement;
}

type JsonObject = Record<string, unknown>;

const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$/;

/** isObject reports whether a parsed JSON value is an object rather than null or an array. */
const isObject = (value: unknown): value is JsonObject => typeof value === 'object' && value !== null && !Array.isArray(value);

/** isPositive reports whether a parsed JSON value is a finite number above zero. */
const isPositive = (value: unknown): value is number => typeof value === 'number' && Number.isFinite(value) && value > 0;

/** isNonNegative reports whether a parsed JSON value is a finite number of at least zero. */
const isNonNegative = (value: unknown): value is number => typeof value === 'number' && Number.isFinite(value) && value >= 0;

/**
 * validateProcessingPrices checks the 12-hour cache-write prices and processing-tier multipliers of
 * one model_configs entry or time-window overlay, mirroring the backend's rules for these fields
 * (model/channel_processing_pricing_config.go).
 * @param modelName - Model the entry belongs to, for the message.
 * @param config - Parsed entry or overlay.
 * @param path - JSON path prefix of config inside the entry, ending in a dot; empty for the entry itself.
 * @returns The first problem as a localizable validation result, or null when the fields are valid.
 */
export function validateProcessingPrices(modelName: string, config: JsonObject, path = ''): ModelConfigsValidationResult | null {
  const problem = findCacheWriteProblem(config, path) ?? findServiceTiersProblem(config.service_tiers, `${path}service_tiers`);
  if (!problem) return null;
  return {
    valid: false,
    error: `Model "${modelName}": ${problem.field} ${FIELD_REQUIREMENTS[problem.requirement]}`,
    errorKey: `validation.model_configs_field_${problem.requirement}`,
    errorParams: { model: modelName, field: problem.field },
  };
}

/**
 * findCacheWriteProblem checks cache_write_12h_ratio in a config and in each of its tiers.
 * @param config - Parsed entry or overlay.
 * @param path - JSON path prefix of config.
 * @returns The first invalid price, or null.
 */
function findCacheWriteProblem(config: JsonObject, path: string): FieldProblem | null {
  if (config.cache_write_12h_ratio !== undefined && !isNonNegative(config.cache_write_12h_ratio)) {
    return { field: `${path}cache_write_12h_ratio`, requirement: 'non_negative' };
  }
  const tiers: unknown[] = Array.isArray(config.tiers) ? config.tiers : [];
  const invalid = tiers.findIndex(
    (tier) => isObject(tier) && tier.cache_write_12h_ratio !== undefined && !isNonNegative(tier.cache_write_12h_ratio)
  );
  return invalid >= 0 ? { field: `${path}tiers[${invalid}].cache_write_12h_ratio`, requirement: 'non_negative' } : null;
}

/**
 * findServiceTiersProblem checks a service_tiers map.
 * @param tiers - Parsed map of tier name to pricing, or undefined when the config omits it.
 * @param path - JSON path of the map.
 * @returns The first invalid field, or null. Tier names are left to the server, which knows the reserved ones.
 */
function findServiceTiersProblem(tiers: unknown, path: string): FieldProblem | null {
  if (tiers === undefined) return null;
  if (!isObject(tiers)) return { field: path, requirement: 'object' };
  for (const [name, tier] of Object.entries(tiers)) {
    const problem = findServiceTierProblem(tier, `${path}.${name}`);
    if (problem) return problem;
  }
  return null;
}

/**
 * findServiceTierProblem checks the pricing of one processing tier.
 * @param tier - Parsed tier pricing.
 * @param path - JSON path of the tier.
 * @returns The first invalid field, or null. A scheduled change needs both its time and its multiplier.
 */
function findServiceTierProblem(tier: unknown, path: string): FieldProblem | null {
  if (!isObject(tier)) return { field: path, requirement: 'object' };
  if (!isPositive(tier.multiplier)) return { field: `${path}.multiplier`, requirement: 'positive' };
  for (const field of ['cached_input_multiplier', 'context_cached_input_multiplier', 'changed_multiplier']) {
    if (tier[field] !== undefined && !isNonNegative(tier[field])) {
      return { field: `${path}.${field}`, requirement: 'non_negative' };
    }
  }
  if (tier.context_tiers_unpriced !== undefined && typeof tier.context_tiers_unpriced !== 'boolean') {
    return { field: `${path}.context_tiers_unpriced`, requirement: 'boolean' };
  }
  const changesAt = tier.changes_at ?? '';
  const scheduled = changesAt !== '';
  if (scheduled && !(typeof changesAt === 'string' && RFC3339.test(changesAt.trim()) && !Number.isNaN(Date.parse(changesAt)))) {
    return { field: `${path}.changes_at`, requirement: 'time' };
  }
  if (scheduled && !isPositive(tier.changed_multiplier)) return { field: `${path}.changed_multiplier`, requirement: 'positive' };
  if (!scheduled && isPositive(tier.changed_multiplier)) return { field: `${path}.changes_at`, requirement: 'time' };
  return null;
}
