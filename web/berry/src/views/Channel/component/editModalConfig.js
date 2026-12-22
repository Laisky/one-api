// editModalConfig holds the Berry channel editor's form validation so the EditModal component
// file only owns form state and rendering.
import * as Yup from 'yup';

/**
 * isClockHHMM reports whether the supplied value is a 24-hour HH:MM clock string.
 *
 * @param {unknown} value The candidate time-window boundary.
 * @returns {boolean} True when the value is a string such as "09:30" or "23:59".
 */
export const isClockHHMM = (value) => typeof value === 'string' && /^([01]\d|2[0-3]):[0-5]\d$/.test(value);

// MODEL_CONFIG_RECOGNIZED_KEYS lists the model_configs entry keys the backend understands: the JSON
// keys of model.ModelConfigLocal (model/channel_pricing_config.go). Every field is optional
// server-side, so an entry such as {"image":{"price_per_image_usd":0.2}}, or the {} the legacy
// image-price migration writes, is valid.
export const MODEL_CONFIG_RECOGNIZED_KEYS = new Set([
  'per_call',
  'per_page',
  'ratio',
  'completion_ratio',
  'cached_input_ratio',
  'cache_write_5m_ratio',
  'cache_write_1h_ratio',
  'cache_write_12h_ratio',
  'service_tiers',
  'tiers',
  'max_tokens',
  'context_length',
  'video',
  'audio',
  'image',
  'embedding',
  'time_windows'
]);

// RFC3339 matches the timestamps the backend accepts for a scheduled price change.
const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$/;

/**
 * processingPriceError checks the 12-hour cache-write prices and processing-tier multipliers of one
 * model_configs entry or time-window overlay, mirroring the backend rules for these fields.
 *
 * @param {string} modelName The model the entry belongs to.
 * @param {object} config The parsed entry or overlay.
 * @param {string} path The JSON path prefix of config inside the entry, ending in a dot; empty for the entry itself.
 * @returns {string} The first problem, or an empty string when the fields are valid.
 */
const processingPriceError = (modelName, config, path = '') => {
  const isObject = (value) => typeof value === 'object' && value !== null && !Array.isArray(value);
  const isNonNegative = (value) => typeof value === 'number' && Number.isFinite(value) && value >= 0;
  const isPositive = (value) => isNonNegative(value) && value > 0;
  const fail = (field, requirement) => `Model "${modelName}": ${path}${field} ${requirement}`;

  if (config.cache_write_12h_ratio !== undefined && !isNonNegative(config.cache_write_12h_ratio)) {
    return fail('cache_write_12h_ratio', 'must be a non-negative number');
  }
  for (const [index, tier] of (Array.isArray(config.tiers) ? config.tiers : []).entries()) {
    if (isObject(tier) && tier.cache_write_12h_ratio !== undefined && !isNonNegative(tier.cache_write_12h_ratio)) {
      return fail(`tiers[${index}].cache_write_12h_ratio`, 'must be a non-negative number');
    }
  }

  if (config.service_tiers === undefined) {
    return '';
  }
  if (!isObject(config.service_tiers)) {
    return fail('service_tiers', 'must be an object');
  }
  for (const [name, tier] of Object.entries(config.service_tiers)) {
    const field = `service_tiers.${name}`;
    if (!isObject(tier)) {
      return fail(field, 'must be an object');
    }
    if (!isPositive(tier.multiplier)) {
      return fail(`${field}.multiplier`, 'must be a positive number');
    }
    for (const key of ['cached_input_multiplier', 'context_cached_input_multiplier', 'changed_multiplier']) {
      if (tier[key] !== undefined && !isNonNegative(tier[key])) {
        return fail(`${field}.${key}`, 'must be a non-negative number');
      }
    }
    if (tier.context_tiers_unpriced !== undefined && typeof tier.context_tiers_unpriced !== 'boolean') {
      return fail(`${field}.context_tiers_unpriced`, 'must be true or false');
    }
    // A scheduled price change needs both its time and its multiplier.
    const changesAt = tier.changes_at ?? '';
    if (changesAt !== '' && !(typeof changesAt === 'string' && RFC3339.test(changesAt.trim()))) {
      return fail(`${field}.changes_at`, 'must be a time such as 2027-03-01T08:00:00Z');
    }
    if (changesAt !== '' && !isPositive(tier.changed_multiplier)) {
      return fail(`${field}.changed_multiplier`, 'must be a positive number');
    }
    if (changesAt === '' && isPositive(tier.changed_multiplier)) {
      return fail(`${field}.changes_at`, 'must be a time such as 2027-03-01T08:00:00Z');
    }
  }
  return '';
};

// validationSchema is the Formik/Yup schema EditModal validates the channel form with before submitting.
export const validationSchema = Yup.object().shape({
  is_edit: Yup.boolean(),
  name: Yup.string().required('名称 不能为空'),
  type: Yup.number().required('渠道 不能为空'),
  key: Yup.string().when(['is_edit', 'type'], {
    is: (is_edit, type) => !is_edit && type !== 33,
    then: (schema) => schema.required('密钥 不能为空')
  }),
  other: Yup.string(),
  models: Yup.array().min(1, '模型 不能为空'),
  groups: Yup.array().min(1, '用户组 不能为空'),
  base_url: Yup.string().when('type', {
    is: (value) => [3, 50].includes(value),
    then: (schema) => schema.required('渠道API地址 不能为空'), // base_url 是必需的
    otherwise: (schema) => schema // 在其他情况下，base_url 可以是任意字符串
  }),
  model_mapping: Yup.string().test('is-json', '必须是有效的JSON字符串', function (value) {
    try {
      if (value === '' || value === null || value === undefined) {
        return true;
      }
      const parsedValue = JSON.parse(value);
      if (typeof parsedValue === 'object') {
        return true;
      }
    } catch (e) {
      return false;
    }
    return false;
  }),
  // model_ratio and completion_ratio validation removed - now handled through model_configs
  model_configs: Yup.string().nullable().test('is-valid-model-configs', '模型配置格式无效', function (value) {
    if (value === '' || value === null || value === undefined) {
      return true;
    }

    try {
      const configs = JSON.parse(value);

      if (typeof configs !== 'object' || configs === null || Array.isArray(configs)) {
        return this.createError({ message: '模型配置必须是JSON对象' });
      }

      for (const [modelName, config] of Object.entries(configs)) {
        if (!modelName || modelName.trim() === '') {
          return this.createError({ message: '模型名称不能为空' });
        }

        if (typeof config !== 'object' || config === null || Array.isArray(config)) {
          return this.createError({ message: `模型"${modelName}"的配置必须是对象` });
        }

        // Validate ratio
        if (config.ratio !== undefined) {
          if (typeof config.ratio !== 'number' || config.ratio < 0) {
            return this.createError({ message: `模型"${modelName}"的ratio无效：必须是非负数` });
          }
        }

        // Validate completion_ratio
        if (config.completion_ratio !== undefined) {
          if (typeof config.completion_ratio !== 'number' || config.completion_ratio < 0) {
            return this.createError({ message: `模型"${modelName}"的completion_ratio无效：必须是非负数` });
          }
        }

        // Validate max_tokens
        if (config.max_tokens !== undefined) {
          if (!Number.isInteger(config.max_tokens) || config.max_tokens < 0) {
            return this.createError({ message: `模型"${modelName}"的max_tokens无效：必须是非负整数` });
          }
        }

        const processingError = processingPriceError(modelName, config);
        if (processingError) {
          return this.createError({ message: processingError });
        }

        if (config.time_windows !== undefined) {
          if (!Array.isArray(config.time_windows)) {
            return this.createError({ message: `Model "${modelName}" time_windows must be an array` });
          }
          for (const [index, window] of config.time_windows.entries()) {
            if (typeof window !== 'object' || window === null || Array.isArray(window)) {
              return this.createError({ message: `Model "${modelName}" time window ${index + 1} must be an object` });
            }
            if (!Array.isArray(window.ranges) || window.ranges.length === 0) {
              return this.createError({ message: `Model "${modelName}" time window ${index + 1} ranges must be a non-empty array` });
            }
            for (const range of window.ranges) {
              if (typeof range !== 'object' || range === null || !isClockHHMM(range.start) || !isClockHHMM(range.end)) {
                return this.createError({ message: `Model "${modelName}" time window ${index + 1} ranges must use HH:MM strings` });
              }
            }
            if (typeof window.overlay !== 'object' || window.overlay === null || Array.isArray(window.overlay)) {
              return this.createError({ message: `Model "${modelName}" time window ${index + 1} overlay must be an object` });
            }
            const overlayError = processingPriceError(modelName, window.overlay, `time_windows[${index}].overlay.`);
            if (overlayError) {
              return this.createError({ message: overlayError });
            }
          }
        }

        // Accept an empty entry or one with at least one recognized key; reject only a non-empty
        // entry whose keys are all unrecognized, which is almost always a typo the backend ignores.
        const entryKeys = Object.keys(config);
        if (entryKeys.length > 0 && !entryKeys.some((key) => MODEL_CONFIG_RECOGNIZED_KEYS.has(key))) {
          return this.createError({
            message: `Model "${modelName}" has no recognized configuration keys (unknown: ${entryKeys.join(', ')})`
          });
        }
      }

      return true;
    } catch (error) {
      return this.createError({ message: `JSON格式无效：${error.message}` });
    }
  }),
  inference_profile_arn_map: Yup.string().nullable().test('is-json', '必须是有效的JSON字符串', function (value) {
    try {
      if (value === '' || value === null || value === undefined) {
        return true;
      }
      const parsedValue = JSON.parse(value);
      if (typeof parsedValue === 'object') {
        return true;
      }
    } catch (e) {
      return false;
    }
    return false;
  })
});
