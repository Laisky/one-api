# Billing Administration Guide

This manual is for One-API administrators who can manage channels, users, and tokens.
It is aligned with the current implementation in `controller/`, `model/`, and `relay/`.

## Menu

- [Billing Administration Guide](#billing-administration-guide)
  - [Menu](#menu)
  - [Scope and Permission Model](#scope-and-permission-model)
  - [Billing Pipeline (Code-Accurate)](#billing-pipeline-code-accurate)
  - [Pricing Resolution and Formula](#pricing-resolution-and-formula)
    - [Units](#units)
    - [Four-Layer Resolution](#four-layer-resolution)
    - [Final Quota Formula](#final-quota-formula)
    - [Tier and Cache Behavior](#tier-and-cache-behavior)
    - [How Tier Pricing Is Defined](#how-tier-pricing-is-defined)
    - [Processing Tiers and Regional Endpoints](#processing-tiers-and-regional-endpoints)
    - [Requests That Another Model Answers](#requests-that-another-model-answers)
    - [Incomplete or Inconsistent Provider Usage](#incomplete-or-inconsistent-provider-usage)
  - [Settings Reference by Admin Page](#settings-reference-by-admin-page)
    - [Channels Page (Billing-Related Fields)](#channels-page-billing-related-fields)
      - [Model Configs Property Reference](#model-configs-property-reference)
        - [Video model](#video-model)
        - [Audio model](#audio-model)
        - [Image model](#image-model)
      - [Tooling Property Reference](#tooling-property-reference)
    - [Users Page (Billing-Related Fields)](#users-page-billing-related-fields)
    - [Tokens Page (Billing-Related Fields)](#tokens-page-billing-related-fields)
  - [Global Billing Options (System-Level)](#global-billing-options-system-level)
  - [Operational Workflows](#operational-workflows)
    - [1. Inspect Defaults Before Creating/Editing a Channel](#1-inspect-defaults-before-creatingediting-a-channel)
    - [2. Apply Channel Pricing and Tooling Overrides](#2-apply-channel-pricing-and-tooling-overrides)
    - [3. Reconcile Request Cost by Request ID](#3-reconcile-request-cost-by-request-id)
    - [4. Record External Consumption](#4-record-external-consumption)
    - [`/api/token/consume` field semantics](#apitokenconsume-field-semantics)
  - [Reference API Surface](#reference-api-surface)
  - [API Field Reference (Detailed)](#api-field-reference-detailed)
    - [`GET /api/channel/pricing/:id` response fields](#get-apichannelpricingid-response-fields)
    - [`PUT /api/channel/pricing/:id` request fields](#put-apichannelpricingid-request-fields)
    - [`GET /api/channel/default-pricing?type=...` response fields](#get-apichanneldefault-pricingtype-response-fields)
    - [`PUT /api/user/` billing-related fields](#put-apiuser-billing-related-fields)
    - [`PUT /api/token/` billing-related fields](#put-apitoken-billing-related-fields)
    - [`GET /api/cost/request/:request_id` response fields](#get-apicostrequestrequest_id-response-fields)
  - [Implementation Caveats (Important)](#implementation-caveats-important)

## Scope and Permission Model

- `GET/PUT /api/channel/*`, `GET/PUT /api/user/*`, `GET /api/group/*` require admin auth.
- Token management (`/api/token/*`) is user auth, but admins can still reason about token billing behavior.
- Request-cost lookup endpoint `GET /api/cost/request/:request_id` is currently exposed without auth middleware.

## Billing Pipeline (Code-Accurate)

1. **Pre-consume reservation**
   - Controllers pre-consume quota for many requests (`PreConsumeTokenQuota`), deducting from both user and token (unless token is unlimited).
2. **Streaming incremental charging**
   - For stream requests, `relay/streaming/tracker.go` flushes quota at interval `STREAMING_BILLING_INTERVAL` (default 3s).
3. **Final reconciliation**
   - `relay/quota.Compute` calculates final total quota from usage + pricing.
   - Delta vs pre-consumed amount is applied by `PostConsumeTokenQuota`.
4. **Accounting records**
   - Usage logs are written (`RecordConsumeLog`).
   - Per-request cost table (`user_request_costs`) is upserted by request ID for `/api/cost/request/:request_id`.

## Pricing Resolution and Formula

### Units

- Internal quota unit conversion is fixed: `QuotaPerUsd = 500000`.
- UI and docs should treat model ratios as **USD per 1M tokens** semantics mapped into quota math.

### Four-Layer Resolution

For model input/output ratio resolution (`relay/pricing/global.go`):

1. Channel override (from channel `model_configs` / override maps)
2. Provider adapter default (`GetDefaultModelPricing`)
3. Global pricing map (merged from configured adapters; default list size is 13)
4. Final fallback
   - input ratio fallback: `2.5 * billingratio.MilliTokensUsd` (= 1.25 quota per token)
   - completion ratio fallback: `1.0`

### Final Quota Formula

`relay/quota/quota.go` computes final quota as:

$$
TotalQuota=\lceil C_{prompt\_noncached}+C_{prompt\_cached}+C_{completion}+C_{cachewrite5m}+C_{cachewrite1h}\rceil+ToolsCost
$$

Where:

- `normal_input_price = used_model_ratio * group_ratio`
- `normal_output_price = used_model_ratio * used_completion_ratio * group_ratio`
- Cached and cache-write prices can override normal input price when present.
- If model/group ratio is non-zero and computed quota <= 0, minimum billed quota is 1.

Tooling cost is appended **after** token cost and is already in quota units.

### Tier and Cache Behavior

- Tier and cache ratios are resolved from adaptor `ModelConfig` via `ResolveEffectivePricing`.
- Cache semantics:
  - negative cached/cache-write ratio => free
  - zero cache-write ratio => fallback to normal input ratio
- Cache reads and cache writes (`cache_write_5m`, which also holds OpenAI's 30-minute writes, `cache_write_1h` and `cache_write_12h`) are part of the prompt tokens in OpenAI-format usage. If a provider reports more of them than prompt tokens, every prompt token is billed once, the dearest classes keep their counts and the cheapest ones give way. The log then carries `billing_estimate_reason: "cache_buckets_exceed_prompt"`.

### How Tier Pricing Is Defined

Tier pricing schema exists in runtime adaptor config (`relay/adaptor/interface.go`):

```json
{
  "ratio": 0.001,
  "completion_ratio": 4,
  "cached_input_ratio": 0.0005,
  "cache_write_5m_ratio": 0.0008,
  "cache_write_1h_ratio": 0.0007,
  "tiers": [
    {
      "input_token_threshold": 200000,
      "ratio": 0.0008,
      "completion_ratio": 4,
      "cached_input_ratio": 0.0004,
      "cache_write_5m_ratio": 0.0006,
      "cache_write_1h_ratio": 0.0005
    },
    {
      "input_token_threshold": 1000000,
      "ratio": 0.0006
    }
  ]
}
```

Field meaning (runtime tier object):

- `input_token_threshold`: this tier becomes active when request prompt tokens are `>= threshold`.
- `output_token_threshold`: when non-zero, the tier also requires completion tokens to be `>= threshold`.
- `ratio`: input token price for this tier.
- `completion_ratio`: output multiplier for this tier; if omitted/zero, inherited from previous effective value.
- `cached_input_ratio`: cached-read input price for this tier.
- `cache_write_5m_ratio`, `cache_write_1h_ratio`: cache-write prices for this tier.

Important implementation constraints:

1. Tier pricing is fully supported by runtime billing (`ResolveEffectivePricing` + `quota.Compute`).
2. Channel persisted `model_configs` supports cache and tier fields (`cached_input_ratio`, `cache_write_5m_ratio`, `cache_write_1h_ratio`, `tiers`).
3. Channel overrides can define tier tables directly. When channel base `ratio`/`completion_ratio` is omitted, runtime falls back to resolved three-layer base values and still applies tier/cache overrides. When the base `ratio` is set, a tier's own `ratio` and `completion_ratio` still apply to the whole request at or above its threshold.

**Claude Sonnet 4 and 4.5.** A request whose prompt exceeds 200,000 tokens, cache reads and writes included, pays twice the input and cache prices and 1.5 times the output price for all of its tokens: USD 6 and 22.50 per million on the Claude API and Foundry, and for Claude Sonnet 4.5 also on Vertex AI, where exactly 200,000 tokens already pay it. Anthropic ended the 1M-token window of these models on 2026-04-30 and refuses such prompts since, so the price matters only for an endpoint that still accepts them. A channel's own price without `tiers` is charged as it is. Bedrock channels, and Vertex AI channels for Claude Sonnet 4, refuse the `context-1m-*` beta with a `400`, because their price lists have no such price.

### Processing Tiers and Regional Endpoints

A request's `service_tier` (`fast`/`priority`, `flex`, `ultrafast`) multiplies the model's token prices. The reservation covers the requested tier, and the charge follows the tier the provider reports.

- **OpenAI and Azure** sell only the tiers in their catalogs or in the channel's `service_tiers`. A request for any other tier is refused with HTTP 400 before dispatch.
- **Every other provider** receives the caller's tier unchanged and is never refused for it. The charge is:

  | Tier in the provider's response | Price |
  | --- | --- |
  | Standard (`default`, `standard`) | Standard price |
  | A paid tier, requested or not | That tier's price |
  | None | The requested tier's price |

  The tier's price is the first of: the channel's `service_tiers`, the provider's catalog, the multiplier OpenAI publishes for the same model ID, and the highest multiplier OpenAI publishes for that tier (2.5 for `priority`, 6 for `ultrafast`). OpenAI's `flex` discount is never assumed.
- A charge that the response or a configured price does not confirm is marked as estimated in the consume log, with `billing_estimate_reason: "service_tier_price_unconfirmed"`.
- If you know that a provider charges nothing extra for a tier, state it in the model's `model_configs` entry: `"service_tiers": {"priority": {"multiplier": 1}}`. The same field sets a provider's real multiplier or a `flex` discount.
- A provider that reports the cost of each request (OpenRouter) is billed the standard price or the reported cost, whichever is higher. The table above applies only when the cost is missing.
- **Mistral** charges 1.75 times the list price of input, cached input and output for `priority`. The price applies to every Mistral chat model, because Mistral lists none; an account without the tier gets an error from Mistral. `auto` reserves the priority price, and the reported tier decides the charge.
- An adaptor that cannot forward `service_tier` to its provider bills the standard price.

An OpenAI channel whose base URL is a data-residency host (such as `https://eu.api.openai.com`) pays OpenAI's 10% surcharge on models released on or after 2026-03-05. OpenAI states the surcharge per endpoint and model without exempting any price, so it applies to tokens, images, audio, video, session time and hosted tools alike. An operator's own price is surcharged too; to keep a price that already includes it, divide it by 1.1.

A Mistral channel whose base URL is a regional host (`https://api.eu.mistral.ai` or `https://api.us.mistral.ai`) pays Mistral's 10% surcharge in the same way, on every model and unit.

Vertex AI publishes prices 1.1 times the global ones for its other locations: for Claude 4.5 and later models, and for Gemini 3 and later models. The gateway sends Gemini 2.5 and later to the global location, so only an endpoint URL of the channel that names another location (`.../locations/us-central1/...`) pays more. Live models cost their listed price everywhere. Google's promotional prices that are paid back as credits are not deducted from the prices of Gemini speech.

### Incomplete or Inconsistent Provider Usage

A charge that the provider's usage does not fully determine is the highest plausible amount, and its consume log says so: `billing_estimated: true`, `estimated_charge: true` and a `billing_estimate_reason`.

**Tokens that only `total_tokens` contains.** In OpenAI's format `completion_tokens` includes reasoning, and `total_tokens` is the prompt plus the completion. Some providers differ. xAI Chat Completions reports 32 prompt and 9 completion tokens with 94 reasoning tokens and a total of 135. The missing tokens are added before billing, and the client sees the corrected counters:

| Tokens missing from both counters | Billed as |
| --- | --- |
| Equal to the reported cache reads or writes | Input, at their cache price |
| Audio input that the provider reports only in seconds | Audio input; a price per second charges the seconds instead |
| Equal to the reported reasoning tokens | Output |
| Anything else | Output, labeled `unattributed_total_tokens_charged_as_output` |

A provider whose counters already add up is never changed, so reasoning inside `completion_tokens` is charged once.

**Missing counters.** A count that the provider reports is always used. A missing one is derived from `total_tokens` when the other is known, and otherwise counted from the answer: text, reasoning text and tool-call arguments. The prompt, with its images and files, is the count made at admission. Such a charge is never below the reservation.

**Embeddings without a token count.** The gateway's own count plus a quarter is charged, labeled `embedding_usage_not_reported`, because the tokenizers of providers can count more. Cloudflare Workers AI states the cost of each answer in a header instead, and the tokens behind that cost are charged without a label.

**Recordings sold by their length.** When a chat provider states no readable number of seconds, the gateway measures the recordings of the request. If it cannot, because the client sent a link for example, the audio tokens of the receipt decide, or else the longest recording that fits the model's context. Such a charge is labeled `audio_duration_unknown_at_longest_recording`.

**Asking for the counters.** Many OpenAI-compatible providers send the usage of a stream only on request. While `ENFORCE_INCLUDE_USAGE` is on, which is the default, the gateway sets `stream_options.include_usage` for them, also for requests that arrive as Claude Messages or Responses. The usage usually arrives in one more chunk with an empty `choices` list. On Cloudflare, Groq, Moonshot, NVIDIA and xAI channels a Chat client receives that chunk only if it set the option itself; the other channels forward it to every client. Mistral and Cerebras do not document the option and are not asked. For a stream that it converts from another format the gateway also records what it delivered, so a stream without counters, or one that breaks, still costs the text, reasoning and tool-call arguments that reached it.

**Output that nobody can see.** When a stream breaks or an answer has no usage, a model may have reasoned without showing it. The charge then adds a plausible amount of hidden output, recorded as `estimated_hidden_output_tokens`:

- The amount is the larger of `DEFAULT_MAX_TOKEN` (2048) and the seconds since the request started times the provider's highest output speed: 200 tokens per second, 1000 for Groq and 3000 for Cerebras. With several choices it is multiplied by their number.
- Visible and hidden output together never exceed the output limit that the provider received, or else the model's maximum. xAI's limit does not cover reasoning, so the model's maximum applies there.
- Nothing is added for a model that does not reason, a request that turns reasoning off, or a provider that streams its full reasoning text (DeepSeek, Moonshot, Zhipu, Z.ai, Alibaba, MiniMax, SiliconFlow, StepFun, Baidu). On other channels, reasoning that the answer showed counts as full text, except where providers show only a summary (OpenAI, Azure, xAI, OpenRouter, Gemini, Vertex AI, Anthropic, AWS Claude, Doubao). A model unknown to the catalogs counts as reasoning only if the request asks for it.
- If neither the usage nor any part of the answer arrived, the same amount stands for the whole output of any model. A model that does not reason costs the reservation instead when the client set an output limit.

**The reservation as a lower bound.** An estimate never costs less than the reservation, with one exception. When the client set no output limit, the reservation of a tiered model covers the model's maximum output, for example 128,000 tokens. A stream that broke after 50 tokens costs its input, those tokens and the hidden output above instead. Background Responses always keep the whole reservation, because they continue after the connection ends. Unfinished turns of a Responses WebSocket follow the same rules.

**Refunds.** A request that the provider refused (for example HTTP 400, 401, 403, 404 or 429), or never received, is refunded in full. HTTP 408, 409, 424 and 499 are not refusals, because the provider may have worked before it sent them. After another failure without any usage the reservation stays charged. When the request is retried on another channel, the failed attempt is free if the provider reported the error itself. If its answer was lost or unusable, it stays charged as an estimate, and the log names the reason (`abandoned_attempt_...`). The same HTTP 5xx error is therefore free when another channel takes over and charged when none is left. A stream that ends before its first event costs its input and the plausible output described above, and the client gets HTTP 502 when no other channel answers. A stream that breaks after it started ends with an error event. The part that arrived stays charged as an estimate, because its token counts are not final. The first round of a gateway tool loop follows the same rules; an error in a later round leaves the earlier rounds and tool calls charged.

**DeepSeek's content review.** A request can ask DeepSeek to review its content with `"safety_check": {"level": "high"}`, in all three API formats. DeepSeek bills the input of a request that this review refuses (HTTP 400 `Content Exists Risk`) at the price of cached input, so it stays charged at that price and is not retried on another channel. DeepSeek's error states no tokens: the gateway counts them, and the log carries `billing_estimate_reason: "refused_input_not_reported"`. The same error without the review is free. The tokens of the review itself are part of the reported output.

### Requests That Another Model Answers

A provider can answer with another model than the requested one, and it bills the model that answered. The gateway reads the `model` of each answer and charges the dearer of the two for the same usage:

- A date suffix, `-latest`, a provider or publisher prefix, and upper or lower case do not make another model.
- The served model needs a price on this channel: yours, or the provider's catalog. Another provider's price is never used. Without a price, the requested model's price stands and one warning is logged.
- Your own price for the requested model stays in force, unless you also set one for the served model, or the requested name is a router.
- When the served model decides the charge, the log entry keeps the requested model and states `served_model` with `billing_estimate_reason: served_model_price`.

**Routers.** A name that lets the provider pick any model has no price of its own. `model-router*`, `auto`, `<publisher>/auto` and `auto-model-*` are refused until you set a price for that name in the channel's `model_configs`. A request then costs at least that price.

- **Azure model router:** Azure adds a routing fee per million input tokens and does not publish its amount in the documentation. The gateway cannot know it, so include it in the price you set.
- **Volcengine Ark endpoints (`ep-...`):** these stay usable without a price, because most of them serve one fixed model. They cost the dearer of the price that applies to the name today and the price of the model Ark names in its answer. If the answer repeats the `ep-...` name, only the first price applies, so set a price for endpoints of expensive models.

**Choice of models.** `models`, `fallbacks`, `providerOptions.gateway.models` and `routing_config.models` are forwarded in Chat, Responses and Claude Messages requests. The channel's model mapping applies to each name. The token must be allowed to use each name, and each needs a price on this channel unless the provider reports its cost (OpenRouter); otherwise the request fails with HTTP 400. The hold covers the dearest name. `"fallbacks": "default"` names none and lets Anthropic retry once, so its hold adds the dearest model that Anthropic permits for the requested one. The charge is that of the model that answered, or that of the dearest name (`model_choice_upper_bound`) when the answer names none of them. `preset` is accepted only where the provider reports its cost.

## Settings Reference by Admin Page

### Channels Page (Billing-Related Fields)

In Modern UI (`web/modern/src/pages/channels`), billing-relevant fields are:

1. **Groups (`groups`)**
   - Purpose: controls which user groups can route traffic to this channel.
   - Billing impact: indirect. User group also determines `group_ratio` multiplier in billing.
   - Example:

```json
{
  "group": "default,vip"
}
```

1. **Model Configs (`model_configs`)**
   - Stored in channel `model_configs` JSON.
   - Supported persisted fields in current channel model:
     - `ratio`
     - `completion_ratio`
     - `cached_input_ratio`
     - `cache_write_5m_ratio`
     - `cache_write_1h_ratio`
     - `cache_write_12h_ratio`
     - `service_tiers`
     - `tiers`
     - `time_windows`
     - `max_tokens`
     - `video` (`per_second_usd`, `base_resolution`, `resolution_multipliers`)
     - `audio` (`prompt_ratio`, `completion_ratio`, `prompt_tokens_per_second`, `completion_tokens_per_second`, `usd_per_second`, `paused_usd_per_second`, `video_input_usd_per_second`, `spoken_reply_text_free`)
     - `image` (`price_per_image_usd`, `prompt_ratio`, size/quality multipliers, min/max images, etc.)
     - `embedding` (`text_token_ratio`, modality token ratios, direct USD-per-unit fields)
   - Example:

```json
{
  "gpt-4o": {
    "ratio": 0.00275,
    "completion_ratio": 4,
    "max_tokens": 128000
  },
  "gpt-4o-mini-audio-preview": {
    "ratio": 0.00015,
    "completion_ratio": 2,
    "audio": {
      "prompt_tokens_per_second": 10,
      "completion_ratio": 2
    }
  }
}
```

#### Model Configs Property Reference

Per-model object keys currently accepted/persisted by channel config (`model.ModelConfigLocal`):

- `ratio` (`number`, `>=0`): base input ratio.
- `completion_ratio` (`number`, `>=0`): output/input multiplier.
- `cached_input_ratio` (`number`): cached-read input price ratio.
- `cache_write_5m_ratio` (`number`, `>=0`): cache-write 5m price ratio. Zero falls back to normal input price.
- `cache_write_1h_ratio` (`number`, `>=0`): cache-write 1h price ratio. Zero falls back to normal input price.
- `cache_write_12h_ratio` (`number`, `>=0`): cache-write 12h price ratio. When omitted, the provider's write-to-input proportion applies to the entry's own input price; without one, a 12h write is charged at 2.5x input and recorded as an estimate.
- `service_tiers` (`object`): prices of the provider's processing tiers, keyed by tier name (`priority`, also accepted as `fast`; `flex`; `ultrafast`; or a provider-specific name). Each tier multiplies the entry's token prices, in every context tier and time window. When omitted, the provider's published multipliers apply to the entry's own price; when present, they replace all of them. A requested tier without a price is refused with HTTP 400 on OpenAI and Azure channels and billed at an estimate elsewhere; see [Processing tiers and regional endpoints](#processing-tiers-and-regional-endpoints).
  - `multiplier` (`number`, `>0`, required)
  - `cached_input_multiplier` (`number`, `>0`, optional): replaces `multiplier` for cache reads.
  - `context_cached_input_multiplier` (`number`, `>0`, optional): replaces it for cache reads in context tiers.
  - `context_tiers_unpriced` (`boolean`, optional): the provider publishes no price in context tiers, so charges there are recorded as estimates.
  - `changes_at` (RFC 3339) and `changed_multiplier` (`number`, `>0`), together: a scheduled price change.
- `tiers` (`array`): tiered pricing entries, each containing:
  - `input_token_threshold` (`integer`, `>=0`)
  - `output_token_threshold` (`integer`, `>=0`, optional)
  - `ratio` (`number`, optional)
  - `completion_ratio` (`number`, optional)
  - `cached_input_ratio` (`number`, optional)
  - `cache_write_5m_ratio` (`number`, optional)
  - `cache_write_1h_ratio` (`number`, optional)
  - `cache_write_12h_ratio` (`number`, optional)
- `time_windows` (`array`): ordered wall-clock pricing overlays evaluated at request start time before tiers.
  - `name` (`string`, optional): display/audit label.
  - `timezone` (`string`, optional): IANA timezone. Empty defaults to `UTC`; daylight-saving changes follow that zone's local wall clock.
  - `ranges` (`array`, required): one or more `{ "start": "HH:MM", "end": "HH:MM" }` ranges. `end <= start` crosses midnight; equal start/end means all day.
  - `days_of_week` (`array`, optional): `0` Sunday through `6` Saturday, evaluated in the window timezone.
  - `date_from` / `date_to` (`YYYY-MM-DD`, optional): local calendar bounds; from is inclusive, to is exclusive.
  - `overlay` (`object`, required): sparse pricing fields. Non-zero numeric fields override the base; zero inherits. Non-empty `tiers` replaces the base ladder. `overlay.time_windows` is rejected.
- `max_tokens` (`integer`, `>=0`): optional model max token cap metadata.
- `video` (`object`):
  - `per_second_usd` (`number`, `>=0`): base USD/sec equivalent metadata.
  - `base_resolution` (`string`): normalized resolution key (e.g. `1280x720`).
  - `resolution_multipliers` (`map[string]number>0`): resolution multipliers.
- `audio` (`object`): applies to audio tokens of chat, Responses, Claude Messages, native Gemini, audio endpoint and Realtime requests, whatever the response format.
  - `prompt_ratio` (`number`, `>=0`): price of an audio input token as a multiple of the text input price. When omitted, a built-in entry that lists audio input charges audio like text; any other model is charged 16 times the text input price, or the text output price if that is higher, and the consume log records `billing_estimate_reason` `unpriced_modality_at_dearest_rate:audio`.
  - `completion_ratio` (`number`, `>=0`): price of an audio output token as a multiple of the audio input price. When omitted, 2 is assumed and recorded in the same way.
  - A model that sells text and audio at one price needs `prompt_ratio` 1 and a `completion_ratio` equal to the text `completion_ratio`. Its charges are then exact and carry no estimate label.
  - `prompt_tokens_per_second` (`number`, `>=0`): converts the duration of uploaded audio to tokens when the provider reports no usage.
  - `completion_tokens_per_second` (`number`, `>=0`): converts speech or a transcript to output tokens when the provider reports no usage. A speech or transcription model with this rate is billed per token.
  - `usd_per_second` (`number`, `>=0`): price of a second of audio. On `/v1/audio/transcriptions` and `/v1/audio/translations` it is the recording, and on `/v1/audio/speech` the generated speech. A chat model with this price and no `prompt_ratio`, such as `voxtral-small-2507`, charges its recordings by the second and its text by the token. The duration is the one the provider reports, or else the one the gateway measures in the request. A recording that nobody can measure, such as a link, is charged by the reported audio tokens or as the longest one the model's context holds, and the consume log records `billing_estimate_reason` `audio_duration_unknown_at_longest_recording`.
  - `spoken_reply_text_free` (`boolean`): the text tokens of a reply that also has audio tokens cost nothing, as for `qwen3.5-omni-plus`. Reasoning, tokens without a modality and replies without audio stay charged. An `audio` object of a channel replaces the built-in one, so state it again there.
  - An audio endpoint refuses a model without any price with HTTP 503 (`model_pricing_not_configured`) before the provider is called, for example `cohere-transcribe-03-2026`. To serve such a model free, state it: `{"input_unit": "seconds", "input_price_usd": 0, "input_price_quantity": 60}`, or `characters` for speech.
  - An entry with a `ratio` and no `audio` object replaces the price of an audio endpoint and always means **quota per token**: one second is `prompt_tokens_per_second` tokens (10 when the model states none), after the minimum duration and the increment. For speech it is quota per character, or per byte for a model sold by bytes. It is never a price per second, minute or hour; use `usd_per_second` for that. Example: `whisper-1` with `{"ratio": 5}` costs 5 × 10 = 50 quota ($0.0001) per second. The consume log names this unit, and also the catalogue price when the ratio is cheaper.
  - A `ratio` that only repeats the built-in one is not such a price: the audio endpoint keeps the published price. The same holds for the outdated defaults that earlier releases stored through "load defaults", such as `0.0555` and `0.02` for Groq's `whisper-large-v3` and `whisper-large-v3-turbo`. No action is needed; the price list shows the price in effect.
  - `paused_usd_per_second` (`number`, `>=0`): USD per paused (standby) second of a duration-priced session such as GPT-Live. Zero or omitted never means free: when `usd_per_second` is set, paused seconds are billed at that active rate, an upper bound the consume log records in `billing_estimate_reason` as `paused_duration_priced_at_active_rate`.
  - `video_input_usd_per_second` (`number`, `>=0`): USD surcharge per active second that carries video input, added to `usd_per_second` for those seconds (GPT-Live 1.2: `0.02/60`, so a video second costs `$0.07/min`). OpenAI reports no video duration, so a GPT-Live WebRTC session whose SDP answer accepts video bills the surcharge on every active second, an upper bound the consume log records in `billing_estimate_reason` as `video_input_surcharge_on_all_active_seconds`. Zero or omitted means the surcharge is unpriced, never free: video seconds keep the funded estimate instead of settling at the audio-only rate.
- `image` (`object`):
  - `price_per_image_usd` (`number`, `>=0`)
  - `prompt_ratio` (`number`, `>=0`)
  - `default_size` (`string`)
  - `default_quality` (`string`)
  - `prompt_token_limit` (`integer`, `>=0`)
  - `min_images` (`integer`, `>=0`)
  - `max_images` (`integer`, `>=0`, and `max_images >= min_images` when both set)
  - `size_multipliers` (`map[string]number>0`)
  - `quality_multipliers` (`map[string]number>0`)
  - `quality_size_multipliers` (`map[quality][size]number>0`)

Validation behavior you should expect:

- Negative numbers are rejected for pricing/count fields.
- Empty model name is rejected.
- A model config entry must contain at least one meaningful field.
- Modern frontend accepts pricing metadata, `max_tokens`, or a non-empty `time_windows` list in each model object; the backend performs final validation for timezone, date, and overlay semantics.

Practical examples by modality:

##### Video model

```json
{
  "gpt-video-1": {
    "ratio": 0.0002,
    "completion_ratio": 1,
    "video": {
      "per_second_usd": 0.03,
      "base_resolution": "1280x720",
      "resolution_multipliers": {
        "1280x720": 1,
        "1920x1080": 1.5,
        "3840x2160": 2
      }
    }
  }
}
```

##### Audio model

```json
{
  "gpt-4o-mini-audio-preview": {
    "ratio": 0.00015,
    "completion_ratio": 2,
    "audio": {
      "prompt_tokens_per_second": 10,
      "completion_tokens_per_second": 10,
      "prompt_ratio": 1,
      "completion_ratio": 2
    }
  }
}
```

##### Image model

```json
{
  "gpt-image-1": {
    "ratio": 0.0001,
    "completion_ratio": 1,
    "image": {
      "price_per_image_usd": 0.04,
      "default_size": "1024x1024",
      "default_quality": "standard",
      "min_images": 1,
      "max_images": 10,
      "size_multipliers": {
        "1024x1024": 1,
        "1792x1024": 1.5
      },
      "quality_multipliers": {
        "standard": 1,
        "hd": 2
      }
    }
  }
}
```

1. **Tooling Config (`tooling`)**
   - Shape: `{ whitelist: string[], pricing: { tool: { usd_per_call|quota_per_call } } }`
   - Cost conversion: if `usd_per_call` is set, tool call cost is `ceil(usd_per_call * QuotaPerUsd)`.
   - Example:

```json
{
  "whitelist": ["web_search"],
  "pricing": {
    "web_search": { "usd_per_call": 0.025 }
  }
}
```

#### Tooling Property Reference

- `whitelist` (`string[]`): allowed built-in tool names for this channel.
  - Empty/omitted means no explicit whitelist restriction.
- `pricing` (`object`): per-tool cost map.
  - Each key is a tool name.
  - Value supports:
    - `usd_per_call` (`number`, `>=0`), converted by `ceil(usd_per_call * 500000)`.
    - `quota_per_call` (`int64`, `>=0`), used directly.

Priority/override behavior:

- Channel tool pricing overrides provider default pricing for the same tool.
- Tool is considered billable/allowed only when effective pricing metadata exists.
- If whitelist is present, tool must also be in whitelist.

1. **Models (`models`)**
   - Primarily routing capability, but affects which model name is billed and therefore which pricing row resolves.

Additional spend-control fields on channel edit page:

- **Rate Limit (`ratelimit`)**
  - Requests/minute guardrail per channel.
  - Not a price multiplier, but directly controls spend velocity.
- **Priority (`priority`)** and **Weight (`weight`)**
  - Routing behavior among eligible channels.
  - Impacts which priced channel receives traffic when multiple channels support same model/group.

### Users Page (Billing-Related Fields)

In `web/modern/src/pages/users/EditUserPage.tsx`:

1. **Quota (`quota`)**
   - User-level total available quota budget.
   - Must be non-negative.
   - Billing always checks user quota; unlimited token does not bypass user quota checks.

2. **Group (`group`)**
   - Maps to `relay/billing/ratio/group.go` group ratio table (`GetGroupRatio`).
   - This multiplier is applied in the final quota formula.

3. **Used Quota (`used_quota`)**
   - Not edited here, but important for audit and dashboards.

Additional admin-relevant behavior:

- User `group` must exist in configured groups and should have a corresponding `GroupRatio` entry, otherwise runtime falls back to multiplier `1`.
- `PUT /api/user/` updates quota/group explicitly; this is the reliable admin path for billing updates.

Example user update payload:

```json
{
  "id": 123,
  "quota": 2000000,
  "group": "vip"
}
```

### Tokens Page (Billing-Related Fields)

In `web/modern/src/pages/tokens/EditTokenPage.tsx`:

1. **Remain Quota (`remain_quota`)**
   - Token-local budget.
   - If `unlimited_quota=false`, requests fail when exhausted.

2. **Unlimited Quota (`unlimited_quota`)**
   - When true, token-level quota checks/deductions are skipped.
   - User-level quota still applies.

3. **Expired Time (`expired_time`)**
   - Expired tokens are not billable because they cannot be used.

4. **Models (`models`)**
   - Optional model allowlist. Restricts spend scope by model.

5. **Status (`status`)**
   - `enabled`, `disabled`, `expired`, `exhausted` influence whether token can spend quota.
   - Update logic can auto-recover status when quota/expiry becomes valid again.

6. **Access constraints (`subnet`)**
   - Not a pricing field itself, but limits where billing-capable requests can originate.

Example token payload:

```json
{
  "name": "prod-token",
  "remain_quota": 1000000,
  "unlimited_quota": false,
  "expired_time": -1,
  "models": "gpt-4o,gpt-4o-mini"
}
```

## Global Billing Options (System-Level)

Besides channel/user/token pages, these global options influence billing behavior:

- `GroupRatio` (option key): JSON map of user-group multipliers.
  Example:

```json
{
  "default": 1,
  "vip": 0.8,
  "svip": 0.6
}
```

- `QuotaPerUnit` (display/conversion setting in options).
- `QuotaRemindThreshold` (quota reminder trigger).
- `PreConsumedQuota` (reservation behavior for certain request paths).

When onboarding from scratch, confirm these global options first, then configure channel/user/token.

## Operational Workflows

### 1. Inspect Defaults Before Creating/Editing a Channel

1. Determine channel type.
2. Call `GET /api/channel/default-pricing?type=<channel_type>`.
3. Parse `data.model_configs` JSON string for default model config map.

### 2. Apply Channel Pricing and Tooling Overrides

Two supported paths:

- **Main channel update** (Modern page uses this): `PUT /api/channel/` with `model_configs` and `tooling`.
- **Pricing endpoint**: `PUT /api/channel/pricing/:id` with `model_configs` and/or legacy maps.

Recommended full channel billing payload example:

```json
{
  "id": 88,
  "name": "openai-compatible-prod",
  "type": 50,
  "group": "default,vip",
  "models": "gpt-4o,gpt-4o-mini,gpt-image-1",
  "model_configs": "{\"gpt-4o\":{\"ratio\":0.00275,\"completion_ratio\":4,\"max_tokens\":128000},\"gpt-4o-mini\":{\"ratio\":0.00015,\"completion_ratio\":2},\"gpt-image-1\":{\"ratio\":0.0001,\"completion_ratio\":1,\"image\":{\"price_per_image_usd\":0.04,\"default_size\":\"1024x1024\",\"default_quality\":\"standard\"}}}",
  "tooling": "{\"whitelist\":[\"web_search\"],\"pricing\":{\"web_search\":{\"usd_per_call\":0.025}}}"
}
```

Alternative pricing-endpoint payload example (narrow override only):

```json
{
  "model_configs": {
    "gpt-4o": {
      "ratio": 0.0025,
      "completion_ratio": 4,
      "max_tokens": 128000
    }
  },
  "tooling": {
    "whitelist": ["web_search"],
    "pricing": {
      "web_search": { "quota_per_call": 12000 }
    }
  }
}
```

DeepSeek-style peak-surcharge example (base ratios are the published list = off-peak
price; peak hours bill at 2x):

```json
{
  "model_configs": {
    "deepseek-v4-flash": {
      "ratio": 0.00000014,
      "completion_ratio": 2.0,
      "cached_input_ratio": 0.0000000028,
      "time_windows": [
        {
          "name": "deepseek-peak",
          "timezone": "Asia/Shanghai",
          "date_from": "2026-07-15",
          "ranges": [
            { "start": "09:00", "end": "12:00" },
            { "start": "14:00", "end": "18:00" }
          ],
          "overlay": {
            "ratio": 0.00000028,
            "cached_input_ratio": 0.0000000056
          }
        }
      ]
    }
  }
}
```

Window order is precedence: the first matching window wins. The selected overlay is merged into the model config, then tiered pricing is resolved. Streaming and realtime requests keep the rate selected by request start time.

The DeepSeek adaptor ships this peak schedule by default for all V4 models
(`deepseek-chat`, `deepseek-reasoner`, `deepseek-v4-flash`, `deepseek-v4-pro`): the
base ratios are the published list (= off-peak / 平时) price, and peak (高峰) hours
`09:00–12:00` and `14:00–18:00` Asia/Shanghai bill every line item at 2x, per
DeepSeek's 2026-06-29 峰谷定价 notice (effective with the V4 official release,
gated by `date_from`). A channel `model_configs` entry overrides the default for
that channel.

### 3. Reconcile Request Cost by Request ID

1. Capture response header `X-Oneapi-Request-Id`.
2. Query `GET /api/cost/request/:request_id`.
3. Response includes `quota` and computed `cost_usd = quota / 500000`.

### 4. Record External Consumption

Use `POST /api/token/consume` (token-authenticated). Current implementation supports lifecycle phases:

- `single` (default)
- `pre`
- `post`
- `cancel`

Minimal single-step example:

```json
{
  "add_used_quota": 1200,
  "add_reason": "external_service_a"
}
```

Two-phase example:

```json
{ "phase": "pre", "add_used_quota": 2000, "add_reason": "job-42" }
```

```json
{ "phase": "post", "transaction_id": "<id>", "final_used_quota": 1600, "add_reason": "job-42" }
```

### `/api/token/consume` field semantics

- `add_used_quota` (`uint64`): quota amount for `single`/`pre` phase, or fallback final amount for `post`.
- `add_reason` (`string`, required): business source label.
- `phase` (`single|pre|post|cancel`, optional): defaults to `single` when omitted.
- `transaction_id` (`string`): required for `post` and `cancel`.
- `final_used_quota` (`uint64`): explicit reconciled final amount for `post`.
- `timeout_seconds` (`int64`): optional hold timeout for `pre` transaction.
- `elapsed_time_ms` (`int64`): optional latency metadata.

## Reference API Surface

| Purpose                       | Method & Endpoint                                      | Notes                                                                                     |
| ----------------------------- | ------------------------------------------------------ | ----------------------------------------------------------------------------------------- |
| Fetch channel pricing         | `GET /api/channel/pricing/:id`                         | Returns `model_ratio`, `completion_ratio`, `model_configs`, `tooling`.                    |
| Fetch adapter/global defaults | `GET /api/channel/default-pricing?type=<channel_type>` | `data.*` fields are JSON strings; OpenAI-compatible channel types use global pricing map. |
| Update channel pricing        | `PUT /api/channel/pricing/:id`                         | Replaces saved channel pricing map with provided `model_configs`.                         |
| Update channel (full)         | `PUT /api/channel/`                                    | Modern UI path; can include `model_configs` and `tooling`.                                |
| Inspect user quota            | `GET /api/user/:id`                                    | Admin endpoint.                                                                           |
| Inspect token quota           | `GET /api/token/:id`                                   | Token owner endpoint.                                                                     |
| Record external billing       | `POST /api/token/consume`                              | Supports `single/pre/post/cancel` phase model.                                            |
| Request cost lookup           | `GET /api/cost/request/:request_id`                    | Returns request-level quota and `cost_usd`.                                               |
| Debug channel merged config   | `POST /api/debug/channel/:id/debug`                    | Channel-level config debug view.                                                          |
| Validate all channels         | `GET /api/debug/channels/validate`                     | Bulk validation for malformed configs.                                                    |

## API Field Reference (Detailed)

### `GET /api/channel/pricing/:id` response fields

- `model_ratio`: map from model to ratio (derived from saved `model_configs`).
- `completion_ratio`: map from model to completion ratio (derived from saved `model_configs`).
- `model_configs`: saved per-model config object.
- `tooling`: parsed tooling config object (whitelist + pricing).

### `PUT /api/channel/pricing/:id` request fields

- `model_configs`: preferred format (`map[string]ModelConfigLocal`).
- `model_ratio`, `completion_ratio`: legacy format (auto-converted into `model_configs`).
- `tooling`: object or JSON string; parser accepts both.

### `GET /api/channel/default-pricing?type=...` response fields

- `data.model_ratio` (JSON string)
- `data.completion_ratio` (JSON string)
- `data.model_configs` (JSON string)
- `data.tooling` (JSON string, optional)

### `PUT /api/user/` billing-related fields

- `id` (required for update)
- `quota` (non-negative)
- `group` (non-empty, max length validation)

### `PUT /api/token/` billing-related fields

- `id` (required)
- `remain_quota`
- `unlimited_quota`
- `expired_time`
- `status`
- `models`

### `GET /api/cost/request/:request_id` response fields

- `request_id`
- `quota`
- `cost_usd` (derived as `quota / 500000`)

## Implementation Caveats (Important)

1. **Channel `model_configs` now persists tier/cache ratio fields**

- Channel-side struct (`model.ModelConfigLocal`) includes `tiers`, `cached_input_ratio`, `cache_write_5m_ratio`, `cache_write_1h_ratio`.
- Runtime billing applies these overrides with channel-first precedence and retains three-layer fallback when base ratio/completion is omitted.

2. **`GET /api/channel/default-pricing` response shape is stringified JSON**
   - `model_ratio`, `completion_ratio`, `model_configs`, and `tooling` are returned as strings.
   - Current `model_configs` construction in this endpoint includes `ratio`, `completion_ratio`, `max_tokens`, and `video`; it does not currently project audio/image/cache/tier fields.
   - Parse JSON before using.

3. **`PUT /api/channel/pricing/:id` does not deep-merge per model**
   - Provided `model_configs` becomes the saved override map for the channel.
   - Models omitted from override fall back to adapter/global pricing.

4. **Tool allowlist and pricing are coupled at runtime**
   - Built-in tools are considered allowed only when pricing metadata exists (provider default or channel override), then whitelist further restricts.
   - What the search, Maps, code and URL tools of Gemini models cost: [Google's tools on Gemini and Vertex AI](../manual/chat_hosted_tool_billing.md#googles-tools-on-gemini-and-vertex-ai).

5. **Streaming billing is incremental and can cut off mid-stream when quota runs out**
   - Flush interval defaults to 3 seconds and is configurable by `STREAMING_BILLING_INTERVAL`.

6. **Admin Create User currently ignores quota/group fields in request body**
   - `POST /api/user/` currently creates user mainly from username/password/display_name flow, then applies default quota/token bootstrap from server config.
   - To set billing quota/group explicitly, update the user afterward via `PUT /api/user/`.

7. **Modern channel form validator expects ratio/completion/max_tokens presence in model configs**
   - Backend supports richer model config fields, but frontend validation currently requires at least one of `ratio`, `completion_ratio`, or `max_tokens` for each model entry.
