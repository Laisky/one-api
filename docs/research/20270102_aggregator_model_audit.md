# Aggregator model catalogs — verified 2027-01-02 UTC

## Contract and scope

Audited ten existing adaptors against the providers' public catalog or pricing sources.
Only exact public token-priced text/vision IDs, or explicitly free hosted-trial IDs,
are added. Prices are **USD per million tokens** and belong to the host, not the
model creator. Existing configurable and historical IDs remain; no inference,
provider credentials, account permissions, production changes, batch/service-tier
contracts, or confidentiality guarantees are qualified. A missing cache price is
unspecified, not a free read; existing resolver fallback remains in force.

| Adaptor | Exact additions | Existing flat token quotes refreshed | Authoritative host evidence |
| --- | ---: | ---: | --- |
| OpenRouter | 21 | 48 | [Catalog](https://openrouter.ai/api/v1/models), [GPT-6.3 Astra](https://openrouter.ai/openai/gpt-6.3-astra), [DeepSeek 1214](https://openrouter.ai/deepseek/deepseek-v4.1-flash-1214), [Gemini Helium](https://openrouter.ai/google/gemini-helium) |
| DeepInfra | 8 | 4 | [Catalog](https://api.deepinfra.com/models/list), [GLM-5.4 detail](https://api.deepinfra.com/models/zai-org/GLM-5.4), [Hy4.1 detail](https://api.deepinfra.com/models/tencent/Hy4.1-flash), [1214 detail](https://api.deepinfra.com/models/deepseek-ai/DeepSeek-V4.1-Flash-1214) |
| Novita | 6 | 1 | [Public model catalog](https://api.novita.ai/v3/openai/models) |
| Together AI | 5 | 0 | [Standard serverless catalog](https://docs.together.ai/docs/serverless/models.md) |
| Fireworks | 8 | 0 | [Standard token pricing](https://docs.fireworks.ai/serverless/pricing), [model library](https://fireworks.ai/models) and exact model cards under https://app.fireworks.ai/models/fireworks/ |
| Cloudflare | 1 | 0 | [Workers AI pricing](https://developers.cloudflare.com/workers-ai/platform/pricing/), [1214 model](https://developers.cloudflare.com/workers-ai/models/deepseek-v4.1-flash-1214/) |
| Cerebras | 1 | 0 | [Public model API](https://api.cerebras.ai/public/v1/models), [shared model catalog](https://inference-docs.cerebras.ai/models/overview) |
| NVIDIA | 3 | 0 | [Native model IDs](https://integrate.api.nvidia.com/v1/models), [Inkling Mini](https://build.nvidia.com/thinkingmachines/inkling-2-mini), [Inkling Small](https://build.nvidia.com/thinkingmachines/inkling-2-small), [Laguna XS](https://build.nvidia.com/poolside/laguna-xs-2.1) |
| Groq | 0 | 0 | [Current model/pricing table](https://console.groq.com/docs/models); public prices already represented |
| SiliconFlow | 0 | 0 | [Provider release notes](https://docs.siliconflow.cn/docs/release-notes/overview); new duration-based ASR requires separate speech-route/pricing qualification |

**53 exact new models; 53 existing flat quotes refreshed.** Source fetches
started 02:32:37 UTC Jan 2; directly retrieved the public catalogs without
authentication. No imported runtime catalogs or generator were added.

### Source response fingerprints

| Public artifact | SHA-256 |
| --- | --- |
| openrouter.json | 0b68b91c3ba8174b14f6e93973a35678bf09f578b941e57d7cacef96e3e8789c |
| deepinfra.json | c9bd01b01c2656b9a194db0bedf40a1245689de2bcca76203ab578323ee64c4b |
| novita.json | 6fc937490f188e878ee92283d9472d38627ad9f38e17ce36c535a6ef3edcdc05 |
| together.md | 28acc022888490ada33f7687618a5c184721ca1502e9065a4907a3dd6ea28eca |
| fireworks.html | 7421177d3315015d80a836500ec254cca6f7a944a92eb795400f8fe04c18889c |
| cloudflare-pricing.html | bc706c7fb29e45826908227bd879da9f38b34e09b637f70739527fc1238555b2 |
| cerebras.json | 1aae9226fc7241e079912a250f4a3b9abdc94f09322d5c3bc9de21c082e8c12f |
| nvidia.json | bf8c492e809d18302d83e4167ef623ddfd3a77a9d4b7bbb3a1212c012109ac2b |
| groq.html | a88c292ffff273a6d551bdb453f17cc495dffd21f6b8515523a739e58b37fd4d |
| siliconflow.html | be1ee8717d4d61235e4c32ab8c868d5d55458331a611ad05478fb63b7ce524cc |


### Tariff and compatibility notes

- OpenRouter GPT-6.3 Astra charges $8/$0.40/$40 with $10 cache writes,
  and $16/$0.80/$60 with $20 writes above **272,000 prompt tokens**;
  the resolver uses the strict threshold 272001. DeepSeek 1214 base is
  $0.30/$0.006/$1.20, with weekday off-peak outside 01:00–04:00 and
  06:00–10:00 UTC and all weekends at $0.15/$0.003/$0.60. The published
  machine catalog's scheduled quote is not replaced with the cheapest
  individual endpoint advertised on the model page.
- OpenRouter Claude Opus/Sonnet 5.6 includes exact five-minute and one-hour
  cache writes. Gemini Helium's published audio input and cache rate equal
  ordinary input and cache; no undisclosed explicit-cache write tariff is
  invented. The OpenRouter public parameter list is preserved; advertised
  reasoning capability is not a claim of an exhaustive tuning vocabulary.
- DeepInfra cents per token are converted to USD per million and the stated
  discount applied once. Qwen4-35B-A3B and Hy4.1-flash show 20% discounts;
  model-detail API output ceilings are provided for GLM-5.4 (131072),
  Hy4.1-flash (131072), and 1214 (393216), but not the five other additions.
  The catalog no longer publishes prior discounts on DaisyRose and Inkling
  Small. Existing forwarded-deprecated-model tariff floors remain tested.
- Novita uses its exact nested decimal fields, not integer display values
  or an inferred second discount. Qwen4-35B-A3B includes the published
  cache write prices. The unresolved Qwen3 VL Plus tier coverage problem
  is retained; generic top-level prices do not establish a complete tariff.
- Together exact named serverless Fast/Spot strings are separately priced
  only when explicitly listed. US-only and dedicated rates are independent.
  Fireworks only uses Standard token quotes and exact model resource names;
  Priority/Flex/Spot-mode quotes are not substituted. Fireworks cards
  display 1M/524K context but no precise max completion ceiling, so the
  context metadata uses the conservative displayed decimal size.
- Cerebras exposes an additional shared preview inkling-2-small in its
  public endpoint. No single quantization label is inferred from mixed
  FP4/BF16 or reasoning effort default from benchmark results.
- NVIDIA models have a card explicitly indicating **Free Endpoint Available**,
  with exact corresponding native-list IDs. The trial is credit/rate limited.
  No dollar rate is invented for contract endpoints. The Qwen4-35B-A3B
  model card shows Free Endpoint **Not available** and Partner Endpoint
  Available; its public-list ID alone cannot justify a free default.
  No NVIDIA Nemotron 4 exact native ID was present. Other specialized
  embedding, segmentation, safety, speech and non-chat APIs are not added.
- SiliconFlow CN release notes announce future Pro/ model retirement Jan 8
  and earlier ASR billing changes. Existing historical aliases remain
  configurable. New speech tariffs require the actual route contract.
  A CN-specific key rotation notice is operational, not a model price.

## Exact new IDs and host rates

A dash denotes unpublished cache-read price. Zero for NVIDIA or the
explicitly free OpenRouter variant denotes the documented hosted trial or free
token rate, not an entitlement to unlimited usage.

| Adaptor | Exact API ID | Input / cached input / output |
| --- | --- | --- |
| openrouter | `moonshotai/kimi-k3.2-flash` | 0.3 / 0.006 / 1.2 |
| openrouter | `tencent/hy4.1-flash` | 0.035 / 0.0015 / 0.1405 |
| openrouter | `anthropic/claude-opus-5.6` | 4 / 0.2 / 20 |
| openrouter | `anthropic/claude-sonnet-5.6` | 2 / 0.1 / 10 |
| openrouter | `prime-intellect/intellect-4` | 0.1 / 0.01 / 0.4 |
| openrouter | `prime-intellect/intellect-4:free` | 0 / 0 / 0 |
| openrouter | `meta/muse-glimmer-1.5` | 0.3 / 0.04 / 1.2 |
| openrouter | `~google/gemini-helium-latest` | 1.5 / 0.075 / 7.5 |
| openrouter | `google/gemini-helium` | 1.5 / 0.075 / 7.5 |
| openrouter | `mistralai/mistral-5-flash` | 0.168 / 0.02 / 0.48 |
| openrouter | `mistralai/mistral-5-nano` | 0.084 / 0.01 / 0.24 |
| openrouter | `nex-agi/nex-ic` | 0.6 / 0.012 / 2.4 |
| openrouter | `deepseek/deepseek-v4.1-flash-1214` | 0.3 / 0.006 / 1.2 |
| openrouter | `openai/gpt-6.3-astra` | 8 / 0.4 / 40 |
| openrouter | `meta/muse-ember-1.1` | 0.07 / 0.002 / 0.35 |
| openrouter | `qwen/qwen4-35b-a3b` | 0.02 / — / 0.15 |
| openrouter | `minimax/minimax-m4` | 0.8 / 0.05 / 3.1 |
| openrouter | `amazon/ergo-1.0` | 1 / 0.03 / 3 |
| openrouter | `inclusionai/ling-3.2-flash` | 0.3 / 0.06 / 0.9 |
| openrouter | `baidu/ernie-5.5-flash-preview` | 0.28 / 0.028 / 1.13 |
| openrouter | `tngtech/deepseek-r1t2-chimera` | 1 / 0.02 / 2.625 |
| deepinfra | `zai-org/GLM-5.4` | 1.19 / 0.2210000051 / 3.74 |
| deepinfra | `Qwen/Qwen4-35B-A3B` | 0.048 / 0.0024 / 0.288 |
| deepinfra | `salesforce-sovereign-intelligence/SOV-Omni-1-Mini` | 0.2 / — / 0.4 |
| deepinfra | `thinkingmachines/Inkling-2-Mini` | 0.075 / 0.015 / 0.3 |
| deepinfra | `inclusionAI/Ling-3.3-flash` | 0.3 / 0.06 / 0.9 |
| deepinfra | `tencent/Hy4.1-flash` | 0.056 / 0.00239999984 / 0.2248 |
| deepinfra | `deepseek-ai/DeepSeek-V4.1-Flash-1214` | 0.098 / 0.00294 / 0.294 |
| deepinfra | `meta-models/Muse-Glimmer-1.5-30B` | 0.3 / 0.039999999 / 1.2 |
| novita | `deepseek/deepseek-v4.1-flash-1214` | 0.3 / 0.006 / 1.2 |
| novita | `zai-org/glm-5.3-flash-z-ai` | 0.15 / 0.03 / 0.5 |
| novita | `zai-org/glm-5.4` | 1.4 / 0.26 / 4.4 |
| novita | `inclusionai/ling-3.3-flash` | 0.35 / 0.035 / 1.4 |
| novita | `qwen/qwen4-35b-a3b` | 0.057 / 0.02 / 0.339 |
| novita | `stepfun/step-5` | 1 / 0.1 / 2.7 |
| togetherai | `deepseek-ai/DeepSeek-V4.1-Flash-1017-spot` | 0.2 / 0.004 / 0.8 |
| togetherai | `deepseek-ai/DeepSeek-V4.1-Flash-1214` | 0.24 / 0.0048 / 0.96 |
| togetherai | `deepseek-ai/DeepSeek-V4.1-Flash-1214-fast` | 0.48 / 0.0096 / 1.92 |
| togetherai | `deepseek-ai/DeepSeek-V4.1-Flash-1214-spot` | 0.075 / 0.0015 / 0.3 |
| togetherai | `stepfun-ai/Step-5` | 1 / 0.1 / 2.7 |
| fireworks | `accounts/fireworks/models/kimi-k3p2-flash` | 0.3 / 0.006 / 1.2 |
| fireworks | `accounts/fireworks/models/deepseek-v4p1-flash-1214` | 0.15 / 0.003 / 0.6 |
| fireworks | `accounts/fireworks/models/glm-5p4` | 1.4 / 0.26 / 4.4 |
| fireworks | `accounts/fireworks/models/minimax-m4` | 0.8 / 0.05 / 3.1 |
| fireworks | `accounts/fireworks/models/inkling-2-mini` | 0.15 / 0.015 / 0.5 |
| fireworks | `accounts/fireworks/models/ultramarine-1p5-flash` | 0.3 / 0.03 / 1.0 |
| fireworks | `accounts/fireworks/models/hy4-flash` | 0.07 / 0.003 / 0.281 |
| fireworks | `accounts/fireworks/models/qwen4-max` | 1.5 / 0.075 / 4.5 |
| cloudflare | `@cf/deepseek-ai/deepseek-v4.1-flash-1214` | 0.3 / 0.006 / 1.2 |
| cerebras | `inkling-2-small` | 0.19 / — / 1.5 |
| nvidia | `thinkingmachines/inkling-2-small` | 0 / 0 / 0 |
| nvidia | `thinkingmachines/inkling-2-mini` | 0 / 0 / 0 |
| nvidia | `poolside/laguna-xs-2.1` | 0 / 0 / 0 |

## Changed, previously listed flat prices

| Adaptor | ID | Prior input/cache/output | Current input/cache/output |
| --- | --- | --- | --- |
| openrouter | `amazon/nova-2-lite-v1` | 0.3 / 0 / 2.5 | 0.33 / 0 / 2.75 |
| openrouter | `deepseek/deepseek-v4-flash-0731` | 0.13 / 0.125 / 0.23 | 0.06 / 0.015 / 0.18 |
| openrouter | `deepseek/deepseek-v4-flash-vision-exp` | 0.2156 / 0.00686 / 0.6468 | 0.2156 / 0.0069 / 0.6468 |
| openrouter | `deepseek/deepseek-v4-pro` | 0.888188 / 0.2 / 1.5082 | 1.3 / 0.1 / 2.6 |
| openrouter | `deepseek/deepseek-v4-pro-0813` | 0.275 / 0.274 / 4.300000000000000000000000001 | 1.32 / 0.044 / 3.96 |
| openrouter | `deepseek/deepseek-v4.1-flash` | 0.051 / 0.018 / 0.48 | 0.05 / 0.024 / 0.24 |
| openrouter | `~deepseek/deepseek-pro-latest` | 0.2475 / 0.25 / 4.400000000000000000000000001 | 1.32 / 0.044 / 3.96 |
| openrouter | `~deepseek/deepseek-v4-flash-latest` | 0.0456 / 0.035 / 0.27 | 0.06 / 0.015 / 0.18 |
| openrouter | `inclusionai/ling-3.1-flash` | 0.075 / 0.015 / 0.225 | 0.4 / 0.08 / 1.2 |
| openrouter | `inclusionai/lingsante-3.1-air-vl` | 0.06 / 0.012 / 0.18 | 0.12 / 0.024 / 0.36 |
| openrouter | `google/gemma-4-26b-a4b-it` | 0.0765 / 0.0425 / 0.255 | 0.032878 / 0.009225 / 0.120553 |
| openrouter | `google/gemma-4-31b-it` | 0.2 / 0 / 0.4 | 0.059 / 0.029 / 0.098 |
| openrouter | `xiaomi/mimo-v2.6-flash-mopd` | 0.25 / 0.025 / 0.5 | 0.5 / 0.05 / 1 |
| openrouter | `qwen/qwen3-coder-30b-a3b-instruct` | 0.07 / 0 / 0.28 | 0.15 / 0 / 0.6 |
| openrouter | `tencent/hy4-flash` | 0.07 / 0.003 / 0.281 | 0.05 / 0.003 / 0.2 |
| openrouter | `cognitivecomputations/dolphin-mistral-24b-venice-edition` | 0.2 / 0 / 0.9 | 0.1 / 0 / 0.45 |
| openrouter | `gryphe/mythomax-l2-13b` | 0.3 / 0.2 / 0.5000000000000000000000000001 | 0.08 / 0 / 0.11 |
| openrouter | `reflection/beam-1.0-501b-a23b` | 0.25 / 0.05 / 1 | 0.26 / 0.04 / 1 |
| openrouter | `ricursiveai/ripple-65b-preview` | 0.1 / 0.025 / 0.3 | 0.2 / 0.02 / 0.6 |
| openrouter | `radixark/daisyrose-27b` | 0.15 / 0.0375 / 1.875 | 0.2 / 0.05 / 2.5 |
| openrouter | `upstage/solar-mini-4-5` | 0.01 / 0.001 / 0.04 | 0.03 / 0.003 / 0.12 |
| openrouter | `qwen/qwen3-235b-a22b-2507` | 0.14 / 0.05 / 0.7999999999999994 | 0.09 / 0 / 0.55 |
| openrouter | `qwen/qwen3-30b-a3b-instruct-2507` | 0.1 / 0.1 / 0.3 | 0.1 / 0.05 / 0.32 |
| openrouter | `qwen/qwen3-next-80b-a3b-instruct` | 0.1 / 0.07 / 1.1 | 0.09 / 0 / 1.1 |
| openrouter | `qwen/qwen3.5-27b` | 0.26 / 0 / 2.6 | 0.195 / 0 / 1.56 |
| openrouter | `qwen/qwen3.6-27b` | 0.25 / 0.025 / 2 | 0.32 / 0 / 3.2 |
| openrouter | `thinkingmachines/inkling` | 1 / 0.17 / 4.05 | 1.2 / 0.27 / 5 |
| openrouter | `thinkingmachines/inkling-2-small` | 0.15 / 0.03 / 0.5 | 0.19 / 0 / 1.5 |
| openrouter | `thinkingmachines/inkling-2-mini` | 0.06 / 0.012 / 0.24 | 0.02475 / 0.01176 / 0.099 |
| openrouter | `nvidia/nemotron-3-ultra-550b-a55b` | 0.5 / 0.1 / 2.15 | 0.3 / 0.06 / 1.2 |
| openrouter | `mistralai/mistral-medium-3-5` | 1.5 / 0 / 7.5 | 1.5 / 0.15 / 7.5 |
| openrouter | `meta/muse-glimmer-30b` | 0.25 / 0.03 / 1.1 | 0.3 / 0.04 / 1.2 |
| openrouter | `z-ai/glm-5` | 1 / 0.2 / 3.2 | 0.6 / 0.12 / 1.92 |
| openrouter | `z-ai/glm-5.1` | 1.4 / 0.26 / 4.4 | 1.19 / 0.6 / 3.74 |
| openrouter | `z-ai/glm-5.2` | 0.62 / 0.14 / 2.42 | 0.065 / 0.055 / 5.2 |
| openrouter | `z-ai/glm-5.3` | 0.0697 / 0.0689 / 1.4 | 0.0774 / 0.0765 / 1.554 |
| openrouter | `z-ai/glm-5.3-flash` | 0.15 / 0.03 / 0.5 | 0.075 / 0.015 / 0.25 |
| openrouter | `~z-ai/glm-flash-latest` | 0.15 / 0.03 / 0.5 | 0.075 / 0.015 / 0.25 |
| openrouter | `moonshotai/kimi-k2.5` | 0.5 / 0.15 / 2.5 | 0.6 / 0.1 / 3 |
| openrouter | `moonshotai/kimi-k3` | 0.192 / 0.182 / 15.9999999999999936 | 0.192 / 0.182 / 15.9 |
| openrouter | `moonshotai/kimi-k3.1-pro` | 0.253 / 0.18 / 8.8 | 0.3 / 0.15 / 8 |
| openrouter | `~moonshotai/kimi-latest` | 0.1453 / 0.14 / 12.2894 | 0.192 / 0.182 / 15.9 |
| openrouter | `~moonshotai/kimi-pro-latest` | 0.2403 / 0.2 / 8.152299999999999999999999999 | 0.3 / 0.15 / 8 |
| openrouter | `openai/gpt-5-mini` | 0.25 / 0.025 / 2 | 0.25 / 0.03 / 2 |
| openrouter | `openai/gpt-5-nano` | 0.05 / 0.005 / 0.4 | 0.05 / 0.01 / 0.4 |
| openrouter | `openai/gpt-oss-120b` | 0.03 / 0.03 / 0.187 | 0.09 / 0 / 0.36 |
| openrouter | `openai/gpt-oss-20b` | 0.17 / 0.09 / 0.3599999999999999999999999999 | 0.03 / 0.03 / 0.13 |
| openrouter | `openai/gpt-oss-safeguard-20b` | 0.17 / 0.09 / 0.3599999999999999999999999999 | 0.07 / 0 / 0.2 |
| deepinfra | `google/gemini-3.7-flash` | 0.75 / 0 / 3.75 | 1.5 / 0 / 7.5 |
| deepinfra | `RadixArk/DaisyRose-27B` | 0.15 / 0.0375 / 1.875 | 0.2 / 0.05 / 2.5 |
| deepinfra | `thinkingmachines/Inkling-2-Small` | 0.285 / 0.0285 / 0.9499999999999999999999999999 | 0.3 / 0.03 / 1 |
| deepinfra | `zai-org/GLM-5.3-Flash` | 0.09 / 0.018 / 0.3 | 0.15 / 0.03 / 0.5 |
| novita | `tencent/hy4` | 0.417 / 0.021 / 1.25049999999999837 | 0.834 / 0.042 / 2.501 |

## Validation

The provider package tests assert all exact new IDs and changed flat quotes,
including native/adaptor discovery, cached-input fallback, strict prompt-token
tiers, weekday and weekend transitions, and unchanged historical IDs.
No authenticated inference or complete deployment qualification is claimed.
