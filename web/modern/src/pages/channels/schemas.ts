import * as z from 'zod';
import type { UseFormReturn } from 'react-hook-form';

type SchemaTranslationFn = (key: string, defaultValue: string) => string;

/**
 * createChannelSchema builds the channel form schema and injects localized
 * validation messages when a translator is provided.
 */
export const createChannelSchema = (tr?: SchemaTranslationFn) => {
  const message = (key: string, defaultValue: string) => tr?.(key, defaultValue) ?? defaultValue;

  return z.object({
    name: z.string().min(1, message('validation.name_required', 'Channel name is required')),
    // Coerce because Select returns string
    type: z.coerce.number<string | number>().int().min(1, message('validation.type_required', 'Channel type is required')),
    // API Key is optional for every channel type on both create and edit; no
    // presence validation is enforced anywhere.
    key: z.string().optional(),
    base_url: z.string().optional(),
    other: z.string().optional(),
    models: z.array(z.string()).default([]),
    hidden_models: z.array(z.string()).default([]),
    model_mapping: z.string().optional(),
    model_configs: z.string().optional(),
    tooling: z.string().optional(),
    system_prompt: z.string().optional(),
    groups: z.array(z.string()).default(['default']),
    // Coerce because inputs emit strings; enforce integers for these numeric fields
    priority: z.coerce.number<string | number>().int().default(0),
    weight: z.coerce.number<string | number>().int().default(0),
    ratelimit: z.coerce.number<string | number>().int().min(0).default(0),
    // Channel config JSON (Go model.ChannelConfig). The object is loose so stored keys this form
    // does not edit, including keys added to the backend later, round-trip unchanged on save
    // instead of being silently stripped.
    config: z
      .looseObject({
        region: z.string().optional(),
        ak: z.string().optional(),
        sk: z.string().optional(),
        user_id: z.string().optional(),
        // Typed overrides of the legacy `other` field: api_version (Azure, Xunfei, Gemini),
        // library_id (AI Proxy Library), and plugin (Ali). The relay prefers a non-empty one over
        // `other`, so the `other` field shows that effective value and an edit of it updates a
        // stored override too (see otherOverride.ts); unrelated saves resend both unchanged.
        api_version: z.string().optional(),
        library_id: z.string().optional(),
        plugin: z.string().optional(),
        // Azure (type 3): the optional Azure Speech endpoint. Empty keeps the channel exactly as
        // before; a value enables Speech for models mapped to azure-speech-openai(-hd) only.
        azure_speech_endpoint: z.string().optional(),
        vertex_ai_project_id: z.string().optional(),
        vertex_ai_adc: z.string().optional(),
        auth_type: z.string().default('personal_access_token'),
        api_format: z.enum(['chat_completion', 'response']).default('chat_completion'),
        // Supported endpoints for this channel (empty means use defaults)
        supported_endpoints: z.array(z.string()).optional(),
        // Per-endpoint full upstream URL overrides, keyed by endpoint name.
        // An empty/absent value for an endpoint means "use the default URL".
        endpoint_urls: z.record(z.string(), z.string()).optional(),
        mcp_tool_blacklist: z.array(z.string()).optional(),
        custom_headers: z.record(z.string(), z.string()).optional(),
        // OpenAI (type 1): the write-only signing secret of the GPT-Live webhook. The server never
        // returns it, so empty means "keep the stored one" and null removes it.
        live_webhook_secret: z.string().nullable().optional(),
        // iFlytek Spark (type 18): APPID|APISecret|APIKey
        spark_app_id: z.string().optional(),
        spark_api_secret: z.string().optional(),
        spark_api_key: z.string().optional(),
        // Tencent Hunyuan (type 23): AppId|SecretId|SecretKey
        tencent_app_id: z.string().optional(),
        tencent_secret_id: z.string().optional(),
        tencent_secret_key: z.string().optional(),
      })
      .prefault({}),
    inference_profile_arn_map: z.string().optional(),
  });
};

type ChannelSchema = ReturnType<typeof createChannelSchema>;

// Enhanced channel schema with comprehensive validation
export const channelSchema: ChannelSchema = createChannelSchema();

/** ChannelFormInput describes values accepted from channel form controls before schema conversion. */
export type ChannelFormInput = z.input<ChannelSchema>;
/** ChannelForm describes validated channel values after schema conversion and defaults. */
export type ChannelForm = z.output<ChannelSchema>;
/** ChannelFormMethods exposes React Hook Form methods with distinct channel input and output types. */
export type ChannelFormMethods = UseFormReturn<ChannelFormInput, unknown, ChannelForm>;
export type ChannelConfigForm = NonNullable<ChannelForm['config']>;

export type ToolPricingEntry = {
  usd_per_call?: number;
  quota_per_call?: number;
};

export type ParsedToolingConfig = {
  whitelist?: string[];
  pricing?: Record<string, ToolPricingEntry>;
};

export type NormalizedToolingConfig = ParsedToolingConfig & {
  whitelist: string[];
};

// Endpoint info returned from the API
export type EndpointInfo = {
  id: number;
  name: string;
  description: string;
  path: string;
};
