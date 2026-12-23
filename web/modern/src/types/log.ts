export type CacheWriteTokensMetadata = {
  ephemeral_5m?: number;
  ephemeral_1h?: number;
  ephemeral_12h?: number;
};

export type LogMetadata = {
  cache_write_tokens?: CacheWriteTokensMetadata;
  /** Processing tier whose price was charged; absent for standard processing. */
  service_tier?: string;
  /** Factor that processing tier, speed and location applied to the standard token prices; absent when it is 1. */
  processing_multiplier?: number;
  user_api_format?: string;
  upstream_api_format?: string;
  upstream_endpoint?: string;
  [key: string]: unknown;
};

export interface LogEntry {
  id?: number;
  uuid?: string;
  type: number;
  created_at: number;
  model_name: string;
  origin_model_name?: string;
  token_name?: string;
  username?: string;
  user_id?: number;
  user_uuid?: string | null;
  channel?: number | string;
  channel_uuid?: string | null;
  channel_name?: string;
  token_uuid?: string | null;
  quota: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  cached_prompt_tokens?: number;
  elapsed_time?: number;
  request_id?: string;
  trace_id?: string;
  content?: string;
  is_stream?: boolean;
  system_prompt_reset?: boolean;
  metadata?: LogMetadata;
}
