# Aggregate and gateway adaptor catalogue audit

Public sources checked 2027-01-02 against the released One API main tree
`0896d0a770c5dc042defd5ee08ef0e8a857fe42d`. No provider keys or paid inference
were used. A publicly documented callable ID is supportable regardless of
operator entitlement; a catalogue entry is not channel activation or account
access. Explicit operator tariffs are required when model pricing is not public.
No training-only ID, account-specific deployment, unsupported route or
undocumented rate is promoted to a default.

## Coverage matrix

| Adaptor | Current source and result |
| --- | --- |
| AIProxy (`aiproxy`) | Legacy [library API](https://docs.aiproxy.io/dev/library) is not retrievable; the implementation inherits historical OpenAI-compatible metadata, excluding OpenAI native-only models. No exact newer host model IDs or tariff can be independently established. Retain legacy defaults and allow operator-configured IDs. |
| Copilot | [Official Copilot model matrix](https://docs.github.com/en/copilot/reference/ai-models/supported-models) is plan/client dependent; display names are not stable callable provider model IDs and prices are credit/subscription-dependent. The adaptor intentionally returns no static list. Do not convert product UI names into API slugs. |
| DeepInfra | [Public model API](https://api.deepinfra.com/models/list): all 90 public non-deprecated text-generation IDs present before this change; missing non-text classes enumerated below. Add exact uniform-rate EmbeddingGemma 2 and two offline transcription models whose [OpenAI-compatible route](https://docs.deepinfra.com/apis/speech) is documented. Two other embedding models have different image and text token rates but published generic response has aggregate prompt tokens, and native rerank request uses plural queries instead of current gateway singular query; require receipt/schema qualification rather than inventing billing. |
| Fireworks | [Headline serverless tariffs](https://docs.fireworks.ai/serverless/pricing) and [serverless model library](https://fireworks.ai/models?modelTypes=Serverless): added exact HY4.1 Flash, Inkling 2 Small, Qwen3.8 Max, Nemotron 3.5 Super VL. Priority rate verified for latter three. Pricing table has Qwen3.8 27B but its [model card](https://fireworks.ai/models/fireworks/qwen3p8-27b) says serverless not supported; Ultramarine 1 Flash non-US exact card unavailable (US version exists); Rune advertises a separate decision-style zero-output tariff, not ordinary verified chat. Legacy Inkling dedicated-only card conflicts with retained historical pricing; do not delete operator compatibility. Marketplace contains hundreds of training/dedicated IDs, not all serverless. |
| Groq | [Official supported list](https://console.groq.com/docs/models) and [120B](https://console.groq.com/docs/model/openai/gpt-oss-120b), [20B](https://console.groq.com/docs/model/openai/gpt-oss-20b), [cache policy](https://console.groq.com/docs/prompt-caching). All 14 current production/preview IDs now represented. Add [Muse Spark Open limited preview](https://console.groq.com/docs/model/meta-models/muse-spark-open) with contact-sales-only explicit operator tariff, not assumed free; always-on reasoning levels low/medium/high/xhigh, default xhigh. Correct 120B and 20B/Safeguard prices and exact 50% cache discounts. Historical Llama enterprise contracts remain compatibility values, not current quotes. |
| Novita | [Public model API](https://api.novita.ai/v3/openai/models) has 34 IDs; only missing qwen/qwen3-vl-plus. [Exact model card](https://novita.ai/models/model-detail/qwen-qwen3-vl-plus) establishes 32K/128K inclusive boundaries, 256K exclusive final tariff edge despite 262K context, 32K output, text/image/video inputs. USD/M below 32K 0.144/0.014/1.434 with 0.18 cache write; 32–128K 0.216/0.022/2.151 with 0.27 write; 128–256K 0.431/0.043/4.301 with 0.539 write. [Prompt cache guide](https://docs.novita.ai/guides/llm-prompt-cache) documents only read-token receipts, not the third-party 5-minute write receipt/admission contract. Do not extend the final price beyond published interval or omit write billing. Specific next qualification: max input, premium write usage and complete quote/settlement. |
| NVIDIA | [NIM catalog](https://build.nvidia.com/models) distinguishes hosted Free Endpoint, Partner and downloadable-only; [canonical hosted featured IDs](https://assets.ngc.nvidia.com/products/api-catalog/featured-models.json) present (Nemotron 3 Ultra, Nemotron 3.5 Super VL, GLM-5.3, DeepSeek V4.1 Flash). Newly surfaced Nemotron 3.5 Decision 8B and Perplexity Decider are decision APIs, not ordinary chat. Download-only NIMs and private/self-hosted IDs do not establish public hosted availability or USD pricing. No verified missing ordinary featured ID. |
| Ollama | [Local/cloud library](https://ollama.com/search) is dynamic; operator pulls local tags, discovery is not a routing allowlist. Current release has newer Qwen4, Muse Glimmer 1.5, Mistral 5, Qwen3.8 etc. Local deployments have no provider token tariff and cloud subscription/usage is distinct; do not invent a public token price or claim all tags are installed. |
| OpenAI-compatible | Generic transport for arbitrary upstream OpenAI-style model IDs; no one provider inventory or tariff. Operator-defined endpoints/model configs, not a native inference provider. |
| OpenRouter | [Live models API](https://openrouter.ai/api/v1/models) and [variant/docs](https://openrouter.ai/docs/guides/routing/model-variants/overview). Added 28 exact separately priced TEE entries and 10 ordinary/free IDs including 3 BYOK-only Mythos, two Gemini aliases, ordinary River/Juice, two actual free GLM variants, and GPT-5.6 Cyber normal BYOK metadata. The model card's entitlement remains upstream; no credentials or specialized actions. Distinct pricing and supported modalities reflect actual host entries. [Override semantics](https://openrouter.ai/docs/client-sdks/go/models/components/pricingoverride) are strictly greater-than thresholds (272001 gateway threshold for the 272000 boundary). The existing implicit cache-write classifier applies to GPT-5.6; Anthropic explicit writes remain explicit. Remaining async batch and special modality/router/access-contract entries enumerated below. |
| Proxy | Generic raw passthrough; operator-configured model names and settlement rules, no provider static catalogue. |
| Replicate | [Language model](https://replicate.com/collections/language-models), [image model](https://replicate.com/collections/text-to-image) official collections expose hundreds of versioned/custom models and model-specific prediction schemas. Existing adaptor is an exact allowlist for synchronous chat/image conversion. Missing [GPT-5.4](https://replicate.com/openai/gpt-5.4) has documented 1,050,000 context, 128K output, $2.50/$15 per million and >272K 2x input/1.5x output; requires schema-specific max_completion_tokens and actual receipt validation (generic current conversion emits max_tokens). Granite 4.2, Nano Banana 2/Pro, Kling v4 image similarly need host-specific prediction schema and pricing, not creator/native tariffs. No speculative generic model acceptance. |
| Together AI | [Serverless list](https://docs.together.ai/docs/serverless/models) compared across chat/vision/audio tables; added exact missing DeepSeek V4.1 Flash 1017 Fast ($0.60/$0.012/$2.40) and Qwen3 TTS 12Hz 1.7B ($20 per million characters). Dedicated endpoint variants and documented US endpoint surcharge are separate price contracts; no switch of configured host. |
| MuAPI | [Dynamic model documentation](https://muapi.ai/docs/models) exposes image, video, music, speech and custom agent/workflow APIs. Existing gateway uses model-native video lifecycle and live request-specific quotes; discovery names are representative not allowlist. No static price inferred from generic catalog or other modalities. |
| Cloudflare | [55-card active catalog](https://developers.cloudflare.com/workers-ai/models/) and [pricing](https://developers.cloudflare.com/workers-ai/platform/pricing/). Add Apertus, EuroLLM and Mistral LoRA public chat model IDs with unpublished rates behind explicit operator tariff gate, and PhoneLLM $0.06/$0.24 per M tokens. Remaining 7 exact active names are bge-reranker-base-v2 and six Clef/Clairic typed decision/extraction models; current Cloudflare adaptor is text/chat/embedding, not those native APIs. Retain old configured IDs without claiming all historical entries remain active. |
| Cerebras | [Public API](https://api.cerebras.ai/public/v1/models) and [shared catalog](https://inference-docs.cerebras.ai/models/overview): all three current IDs (inkling-2-small preview, qwen-3.8-27b, gpt-oss-120b) present. Dedicated account-scoped deployments and their negotiated prices are not omissions of shared static IDs. |

## Flat tariff comparison

Compiled model configuration was compared against the public APIs, independently
of string presence. Novita's 33 existing active flat-chat tariffs match. DeepInfra's
90 active public text-generation tariffs match after applying each published
discount (Qwen4-35B-A3B and HY4.1 Flash 20%, Kimi K3.1 Pro 5%).

OpenRouter had 316 comparable ordinary flat-text tariffs on the released
snapshot: 307 matched the public price; 9 mismatches are reconciled below
against the exact model page and [endpoint API](https://openrouter.ai/api/v1/models).
The default is the published standard global model tariff, not a Flex,
Priority, regional, negotiated, or otherwise provider-selected tariff. The
existing reported-cost floor and explicit operator overrides remain unchanged;
a default is not a quote for every route.

| Model | Old USD/M input / output / cache read | Qualified standard default |
| --- | --- | --- |
| [Gemini 4 Carbon](https://openrouter.ai/google/gemini-4-carbon) | 2 / 10 / .1 (Flex) | 4 / 20 / .2 |
| [Gemini 4 Argon](https://openrouter.ai/google/gemini-4-argon) | 2 / 10 / .1 (no current matching endpoint) | 4 / 20 / .2 |
| [DeepSeek Flash latest](https://openrouter.ai/~deepseek/deepseek-flash-latest) | .02 / .20 / .001 | current 1214 alias: .15 / .6 / .003 off-peak; .3 / 1.2 / .006 peak |
| [Gemini 3.8 Flash](https://openrouter.ai/google/gemini-3.8-flash) | .825 / 4.125 / .0825 | 1.5 / 7.5 / .15; list's 1.65 / 8.25 / .165 is verified Google regional surcharge, not standard |
| [Gemini 3.7 Flash](https://openrouter.ai/google/gemini-3.7-flash) | .75 / 3.75 / .075 (Flex) | 1.5 / 7.5 / .15 |
| [Sakana Namazu](https://openrouter.ai/sakana/sakana-namazu) | .95 / 4 / .15 | 1.9 / 6 / .3 (sole provider) |
| [Gemini 3.6 Flash](https://openrouter.ai/google/gemini-3.6-flash) | .75 / 3.75 / .075 (Flex) | 1.5 / 7.5 / .15 |
| [Gemini Pro latest](https://openrouter.ai/~google/gemini-pro-latest) | 2 / 10 / .1 | current Carbon alias: 4 / 20 / .2 |
| [Gemma 4 31B](https://openrouter.ai/google/gemma-4-31b-it) | .059 / .098 / .029 | .083 / .14 / .042 (catalog and current PrimeIntellect endpoint) |

Gemini 3.6/3.7/3.8 public standard storage is .083333333 USD/M tokens
per 5 minutes; explicit writes therefore cost 1.583333333 including input.
Gemini 4 Carbon/Argon and the current Pro alias do not publish a storage
premium on the model or endpoint API; omit it rather than treating an
unpublished premium as a verified charge. Zero config means normal input
fallback, not free input. Provider receipt floors remain in force.

### Tier and clock qualification

All 57 active originally tiered/clock-configured IDs were compared (the
54 former tiered entries have 109 explicit base/threshold test rows, including
the now-flat Sonnet; three clock entries have boundary tests). Per
[OpenRouter override schema](https://openrouter.ai/docs/client-sdks/go/models/components/pricingoverride),
minimum prompt thresholds are strict; UTC start is inclusive, end exclusive,
and crossing midnight wraps. Published absent fields inherit base prices.
Google's cache-write storage component is added to input per the cache
metering contract, not mistaken for the total input charge.

- 50 entries require no change: 48 active tier configs (including Haiku,
  Seed, Gemini Pro previews, OpenAI long context except the two Sol models,
  Qwen except the three named below, Sakana Fugu, xAI Grok and current aliases)
  and 2 clock configs (DeepSeek 1214 and Minimax M3.1 Flash). The latter's
  standard provider schedule is .075/.3/.0075 UTC 15:00–01:00;
  .15/.6/.015 UTC 01:00–15:00.
- 7 corrected: [GPT-5.6 Sol](https://openrouter.ai/openai/gpt-5.6-sol) and
  [Sol Pro](https://openrouter.ai/openai/gpt-5.6-sol-pro) standard global
  5/30/.5/cache-write 6.25; >272000 10/45/1/write 12.5
  (Sol list shows the 10% regional price, which its own card distinguishes).
  [Claude Sonnet 4.5](https://openrouter.ai/anthropic/claude-sonnet-4.5)
  currently has no >200000 price override on the model-list or sole Bedrock
  endpoint; standard 3/15/.3 with 5-min/1h writes 3.75/6 over 1M context.
  Alibaba Qwen 3.5 Plus 20260420, 3.6 Flash and 3.6 Plus each have cache-read
  rates missing locally: .03/.0375, .01875/.075, .0325/.13 respectively
  at base and >256000; model and endpoint APIs agree. DeepSeek Flash 1017
  now has flat .04/.3/.0111 at the advertised Wafer endpoint; an Alibaba-only
  .09/.36/.0018 off-peak, .18/.72/.0036 peak schedule is not the model-level
  default. Retain model-specific 1214 schedule, matching the current alias
  and native DeepSeek endpoint: weekdays 01:00–04:00 and 06:00–10:00
  UTC peak .3/1.2/.006, all other hours .15/.6/.003.
- 13 historical entries were no longer in the current public list:
  `anthropic/claude-sonnet-4`, `bytedance-seed/seed-1.6`,
  `bytedance-seed/seed-1.6-flash`, `bytedance-seed/seed-2.0-code`,
  `google/gemini-2.5-pro`, `google/gemini-2.5-pro-preview`,
  `qwen/qwen-plus-2025-07-28`, `qwen/qwen3-coder-plus`,
  `qwen/qwen3-max`, `qwen/qwen3-max-thinking`, `qwen/qwen3.6-max-preview`,
  `tencent/hy4-preview`, `x-ai/grok-build-0.1`. Keep existing compatibility
  configs, without representing them as currently verified public tariffs.
  Nine non-simple configurations and the flat audio input tariffs are
  covered in [modality qualification](openrouter_modality_tariffs.md), with
  four distinct image-output token contracts still requiring implementation.

## Verified unresolved catalog dimensions

OpenRouter asynchronous batch entries are specifically served by the [Batch API](https://openrouter.ai/docs/guides/features/batch-api), not synchronous inference at discounted prices. The batch API submits base slug and resolves the variant itself. The following public `:batch` entries remain outside synchronous defaults. Other omissions are video/image/audio-output billing, router dynamic prices (`-1` denotes no fixed tariff), a distinct provider image-token tariff, or GPT-6.2 Cyber's documented special Responses access-program contract (normal approved BYOK is not silently converted into a specialized access operation). No access-program/credential changes are made.

### OpenRouter: 92 batch entries

`amazon/ergo-1.0:batch`, `anthropic/claude-fable-5.1:batch`, `anthropic/claude-fable-5.2:batch`, `anthropic/claude-fable-5:batch`, `anthropic/claude-haiku-4.5:batch`, `anthropic/claude-haiku-5.5:batch`, `anthropic/claude-opus-4.5:batch`, `anthropic/claude-opus-4.6:batch`, `anthropic/claude-opus-4.7:batch`, `anthropic/claude-opus-4.8:batch`, `anthropic/claude-opus-5.5:batch`, `anthropic/claude-opus-5.6:batch`, `anthropic/claude-opus-5:batch`, `anthropic/claude-sonnet-4.6:batch`, `anthropic/claude-sonnet-5.5:batch`, `anthropic/claude-sonnet-5.6:batch`, `anthropic/claude-sonnet-5:batch`, `deepseek/deepseek-v4-flash-0731:batch`, `deepseek/deepseek-v4.1-flash-1017:batch`, `deepseek/deepseek-v4.1-flash-1214:batch`, `deepseek/deepseek-v4.1-flash:batch`, `google/gemini-3-flash-preview:batch`, `google/gemini-3.1-flash-lite-image:batch`, `google/gemini-3.1-flash-lite:batch`, `google/gemini-3.1-pro-preview:batch`, `google/gemini-3.5-flash-lite:batch`, `google/gemini-3.5-flash:batch`, `google/gemini-3.6-flash:batch`, `google/gemini-3.7-flash:batch`, `google/gemini-3.8-flash:batch`, `google/gemini-4-argon:batch`, `google/gemini-4-carbon:batch`, `google/gemini-4-hydrogen:batch`, `google/gemini-4-neon:batch`, `google/gemini-helium:batch`, `google/gemini-nano-banana-2.1:batch`, `google/gemini-nano-banana-3:batch`, `meta/muse-glimmer-30b:batch`, `minimax/minimax-m3:batch`, `mistralai/ministral-8b-2512:batch`, `mistralai/mistral-large-2512:batch`, `mistralai/mistral-medium-3-5:batch`, `mistralai/mistral-small-2603:batch`, `moonshotai/kimi-k3.1-pro:batch`, `moonshotai/kimi-k3:batch`, `morph/morph-v3-large:batch`, `openai/gpt-4.1-mini:batch`, `openai/gpt-4.1:batch`, `openai/gpt-4o-mini:batch`, `openai/gpt-4o:batch`, `openai/gpt-5.1:batch`, `openai/gpt-5.2-pro:batch`, `openai/gpt-5.2:batch`, `openai/gpt-5.4-mini:batch`, `openai/gpt-5.4-nano:batch`, `openai/gpt-5.4-pro:batch`, `openai/gpt-5.4:batch`, `openai/gpt-5.5-pro:batch`, `openai/gpt-5.5:batch`, `openai/gpt-5.6-luna-pro:batch`, `openai/gpt-5.6-luna:batch`, `openai/gpt-5.6-sol-pro:batch`, `openai/gpt-5.6-sol:batch`, `openai/gpt-5.6-terra-pro:batch`, `openai/gpt-5.6-terra:batch`, `openai/gpt-6-astra-pro:batch`, `openai/gpt-6-astra:batch`, `openai/gpt-6-luna-pro:batch`, `openai/gpt-6-luna:batch`, `openai/gpt-6-sol-pro:batch`, `openai/gpt-6-sol:batch`, `openai/gpt-6.1-sol-pro:batch`, `openai/gpt-6.1-sol:batch`, `openai/gpt-6.1-terra-pro:batch`, `openai/gpt-6.1-terra:batch`, `openai/gpt-6.2-astra-pro:batch`, `openai/gpt-6.2-astra:batch`, `openai/gpt-6.2-sol-pro:batch`, `openai/gpt-6.2-sol:batch`, `openai/gpt-6.3-astra:batch`, `openai/gpt-oss-120b:batch`, `openai/gpt-oss-20b:batch`, `qwen/qwen3.7-plus:batch`, `qwen/qwen3.8-27b:batch`, `qwen/qwen3.8-max-0902:batch`, `qwen/qwen4-35b-a3b:batch`, `thinkingmachines/inkling-small:batch`, `x-ai/grok-4.3:batch`, `x-ai/grok-4.6:batch`, `x-ai/grok-4.7:batch`, `z-ai/glm-5.3-flash:batch`, `z-ai/glm-5.3:batch`

#### Batch implementation qualification

The [quickstart](https://openrouter.ai/docs/batch-quickstart) confirms that
the API accepts a single base model and endpoint per job, not synchronous
`:batch` requests. The 92 IDs comprise 89 text-output and three
image/text-output models (Gemini Nano Banana 2.1, Nano Banana 3, Gemini 3.1
Flash Lite Image). No batch embeddings or audio-output models appear in
this snapshot. Counts by model family: OpenAI 36, Anthropic 16, Google 16
(including the three image entries), DeepSeek 4, Qwen 4, Mistral 4, xAI 3,
Moonshot 2, Zhipu 2, Amazon 1, Meta 1, Thinking Machines 1, MiniMax 1, Morph 1.

The gateway has no `/v1/batches` route and its Files routes return not implemented.
Existing durable asynchronous video task code is media lifecycle-specific, not
a generic metered batch facility. A proxy pass-through would not establish
per-tenant job ownership, aggregate reservation or terminal settlement.

A dedicated protocol implementation should begin with the 89 text-output
models and their supported Chat Completions / Responses / Messages variants.
For each, select its exact batch-specific public price and capability (never
assume universal 50% discount), bound admission, retain tenant ownership,
channel and selected tariff snapshot, hold estimated quota, and settle once
on verified final usage/cost including partial failures, cancellations,
provider changes and restart recovery. Retrieve results by authenticated
cursor without exposing other tenants. Validate syntax, cap sizes/requests
and require valid model identity for each row. Mocked acceptance must cover
duplicate submission/reconciliation, no debit on definite rejection,
ambiguous 202/timeout, ledger restart and exactly-once settlement.
Do not enable batch callbacks, BYOK bulk storage URI extensions or third-party
file handling in the first phase. The three image-output models need separate
per-image pricing and result artifact/expiry handling in the same lifecycle.
Batch support is thus a new feature with its own deployment qualification,
not a missing static price or a reason to relax synchronous allowlists.

### OpenRouter: 17 other entries

Of the 109 total omitted entries at this snapshot: 92 require asynchronous batch
lifecycle; 7 require specialized transport/receipt qualification (3 image-output,
2 video-output, 1 audio-output, 1 special Responses access-program); 8 have no fixed
router tariff (`-1`); 2 have separate/ambiguous rate semantics (Scaledown's
zero-output price and SubQ's distinct image-token billing). No unclassified “other”
IDs remain. The public listing is dynamic, so a future query may return a different
ID count, not a change to this audited source tree.

`google/gemini-3.1-flash-lite-image`, `google/gemini-nano-banana-2.1`, `google/gemini-nano-banana-3`, `google/gemini-omni-1.1-flash`, `google/gemini-omni-1.2-flash`, `google/lyria-4`, `nvidia/switchyard`, `openai/gpt-6.2-cyber`, `openrouter/auto`, `openrouter/auto-beta`, `openrouter/auto-code`, `openrouter/bodybuilder`, `openrouter/fusion`, `openrouter/pareto-code`, `scaledown/toolcall-fast`, `subquadratic/subq-savant-1.5`, `typesafe/jev-router`

### DeepInfra: 56 active non-deprecated IDs remaining

- automatic-speech-recognition (2): `nvidia/Nemo3-ASR-Streaming`, `nvidia/Nemotron-3-Diarization`
- decision (3): `Cloudflare/clef`, `nace-ai/drex-max-v2`, `nvidia/NVIDIA-Nemotron-3.5-Decision-8B-NVFP4`
- embeddings (2): `nvidia/Nemotron-3.5-Embed-1B-BF16`, `nvidia/Nemotron-3.5-Embed-8B-BF16`
- reranker (2): `nvidia/Nemotron-3.5-Rerank-8B-BF16`, `nvidia/llama-nemotron-rerank-vl-1b-v2`
- text-to-image (12): `Bria/fibo-2.0`, `Bria/fibo_edit-1.5`, `Bria/remove_background_guided`, `ByteDance/Seedream-5.0-Pro`, `ByteDance/Seedream-5.5`, `PrunaAI/p-image-2`, `Qwen/Qwen-Image-3.0-Pro`, `google/gemini-3-pro-image`, `google/nano-banana-2`, `google/nano-banana-2-lite`, `google/nano-banana-pro`, `inclusionAI/Ming-Image-0.2-Design`
- text-to-music (1): `ACE-Step/acestep-v15-xl-sft`
- text-to-video (32): `Bria/video_eraser`, `Bria/video_foreground_mask`, `Bria/video_increase_resolution`, `Bria/video_mask_by_key_points`, `Bria/video_mask_by_prompt`, `Bria/video_remove_background`, `ByteDance/Seedance-2.0`, `ByteDance/Seedance-2.5`, `FastVideo/FastWan2.2-TI2V-5B-FullAttn-Diffusers`, `Lightricks/LTX-2.3-Fast`, `Lightricks/LTX-2.3-Pro`, `Lightricks/LTX-2.5-Fast`, `Lightricks/LTX-2.5-Pro`, `Lightricks/LTX-AlphaGen`, `Lightricks/LTX-Compositing`, `Lightricks/LTX-HDR`, `Lightricks/LTX-Layout-to-Render`, `Lightricks/LTX-Reframe`, `Lightricks/LTX-Shot-Edit`, `Lightricks/LTX-Upscale`, `Pixverse/Pixverse-6-I2V`, `Pixverse/Pixverse-6-T2V`, `Pixverse/Pixverse-T2V`, `Pixverse/Pixverse-T2V-HD`, `PrunaAI/p-video`, `PrunaAI/p-video-avatar`, `Wan-AI/HappyWan`, `Wan-AI/Wan2.2-T2V-A14B`, `Wan-AI/Wan2.7-I2V`, `Wan-AI/Wan3.0-Video`, `google/veo-3.1`, `google/veo-3.1-fast`
- zero-shot-image-classification (2): `openai/clip-vit-base-patch32`, `openai/clip-vit-large-patch14-336`
