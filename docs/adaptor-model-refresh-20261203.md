# Adaptor model refresh — 2026-12-03

## Problem and reproduction

One API's built-in discovery and fallback billing still reflected the November
catalogs. At baseline `00ccd767`, the discovery/pricing regression shows that
StepFun Step 5 and GLM-5.4 are absent from their supported routes. It also
detects the old Novita Hy4 Flash discount and stale OpenRouter and DeepInfra
token prices. Listing absence on a public catalog is not evidence that an
operator's configured ID must be removed.

## Solution

Update provider-owned model families using host-specific primary sources.
The effective catalog golden shows the exact behavioral differences. No
runtime catalog fetch, cross-provider price inheritance, settings migration,
credential change, or production inference was added. No existing model IDs
are removed. Existing channel-specific pricing still takes precedence.
Pricing defaults change only for the audited rows; quoted OpenRouter fallback
prices are not a ceiling on any selected endpoint or the provider's reported
settlement cost.

- **StepFun:** GA `step-5` uses CNY **7 / 0.70 / 20** per million
  uncached input / cached input / output tokens. The Preview default
  `0.35` cache rate is retained for prior eligible accounts. The current
  relay intentionally does not advertise explicit reasoning-effort forwarding
  for the new ID; this change does not add the provider's native Responses,
  Messages, or StepAudio protocols.
- **BigModel, Z.AI, Alibaba Model Studio and OpenRouter:** add the independently
  documented GLM-5.4 IDs. BigModel and Beijing Model Studio charge CNY
  **8 / 2 / 28**; Z.AI and the OpenRouter routing default publish USD
  **1.40 / 0.26 / 4.40**. Alibaba's documented compatible route is qualified
  for discovery, not the legacy DashScope protocol. No paid cache-write SKU
  is inferred from a limited-time free notice. OpenRouter's aggregate
  completion ceiling conflicts with the publisher's 128K maximum; new GLM
  discovery uses the conservative 131,072 cap. The moving GLM flagship
  alias now points to GLM-5.4, and both GLM aliases use the higher
  dimension-by-dimension quote where the target differs.
- **OpenRouter:** add 11 exact IDs for the published Step 5, GLM-5.4, Ling,
  Solar, MiMo, Kimi alias, Flint free variants and ScaleDown Toolcall free.
  Explicitly free variants are not generalized to paid aliases. The flat
  tariff recheck deliberately excludes scheduled/tiered or specialized
  rates, unpublished cache prices, and GLM-5.2's outlier aggregate quote.
  Gemini aliases and Amazon Ergo advertise separate metering/capabilities
  and are not exposed as newly supported contracts by this pass.
- **Novita and DeepInfra:** use Novita's exact net USD quote after the Hy4 Flash
  discount ended; apply DeepInfra's public discount once. The DeepInfra
  deprecation floors continue to cover both old and replacement tariffs.
  Unqualified media or incomplete tier ranges are not imported. Public
  metadata and division artifacts below the existing comparison tolerance
  were not treated as tariff changes.
- **Lifecycle:** annotate Claude Sonnet 4.5's native retirement, Gemini
  Developer Argon's upcoming Carbon redirect, and two scheduled SiliconFlow
  retirements without deleting the old IDs or conflating hosted providers.
  OpenAI `chat-latest` was refreshed on November 24 with unchanged token
  rates; the existing GPT-5.6 Sol December pricing transition is retained.

The following tables are a dated public-source comparison, not proof of live
tenant access or exhaustive certification of regional contracts. For dynamic
feeds, price units are USD per million, except providers marked CNY above.
Deployment and subscription prices are not interchangeable with pay-as-you-go
API prices.

## Complete adaptor coverage

| Adaptor | Source and December 3 disposition |
| --- | --- |
| ai360 | [360 Model Hub](https://ai.360.com/open/en/models) is a different router from the legacy adaptor. Modern Hub prices not copied to the legacy host. |
| aiproxy | [Library docs](https://docs.aiproxy.io/dev/library) not readable; no upstream model or tariff inheritance added. |
| ali | [Model Studio releases](https://help.aliyun.com/zh/model-studio/newly-released-models) and [tariffs](https://help.aliyun.com/zh/model-studio/model-pricing). New third-party GLM-5.4 card specifies the compatible path; no native DashScope entry. The retired Qwen4 Max preview was not an existing default. |
| alibailian | [Beijing GLM-5.4 model card](https://help.aliyun.com/en/model-studio/glm-5-4-by-zhipu) supplies the new exact ID, capabilities and tariff. Do not import subscription terms. |
| anthropic | [Model overview](https://platform.claude.com/docs/en/models/overview), [pricing](https://platform.claude.com/docs/en/about-claude/pricing) and [deprecations](https://platform.claude.com/docs/en/about-claude/model-deprecations): retain current 5-series prices and annotate Sonnet 4.5 retirement. |
| aws | [Bedrock model history](https://docs.aws.amazon.com/bedrock/latest/userguide/bedrock-ug-doc-history.html) and [Ergo model card](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-amazon-ergo-1-0.html). Ergo publishes global cross-region USD 1 / 0.03 / 3 and 1.25 for 30-minute writes; its model-specific transport/receipts are not supported by the current dispatch registry. |
| azure | [Foundry catalog](https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/models-sold-directly-by-azure) and [Azure pricing](https://azure.microsoft.com/en-us/pricing/details/azure-openai/). Deployment- and region-specific prices are not inferred from OpenAI's list. |
| baichuan | [Official prices](https://platform.baichuan-ai.com/prices); retain CNY M3 and M3 Plus and separate embedding/per-call meters. |
| baidu | [Qianfan V1 migration](https://cloud.baidu.com/doc/qianfan/s/rmse4vxp8); no modern V2 catalog copied into the historical OAuth route. |
| baiduv2 | [Qianfan model list](https://cloud.baidu.com/doc/qianfan/s/rmh4stp0j) and [prices](https://cloud.baidu.com/doc/qianfan/s/wmh4sv6ya). Keep published timeline/plan distinctions; public Token Plan discounts are not online inference prices. |
| cerebras | [Public API](https://api.cerebras.ai/public/v1/models) and [overview](https://inference-docs.cerebras.ai/models/overview); existing GPT-OSS 120B and GLM remain scoped to the public catalog, not dedicated deployments. |
| cloudflare | [Workers AI changelog](https://developers.cloudflare.com/changelog/product/workers-ai/) and [pricing](https://developers.cloudflare.com/workers-ai/platform/pricing/). Preserve Workers-specific Neuron and retired-model policies, not another provider's token rates. |
| cohere | [Model catalog](https://docs.cohere.com/docs/models) and [pricing](https://cohere.com/pricing). Keep native Command/North/Embed defaults; new Rerank meters are not an existing per-request SKU. |
| common | Shared helper package: no upstream catalog. |
| copilot | [GitHub's supported models](https://docs.github.com/en/copilot/reference/ai-models/supported-models) list product choices and entitlements, not a standalone public token tariff. |
| coze | [Coze Premium](https://www.coze.com/premium) did not expose a readable tariff for the configured-bot API. |
| deepinfra | [Public catalog](https://api.deepinfra.com/models/list), [GLM Flash card](https://deepinfra.com/zai-org/GLM-5.3-Flash) and [deprecation rules](https://docs.deepinfra.com/models.md); keep forwarding floors on historic IDs. |
| deepl | [Usage and billing](https://support.deepl.com/hc/en-us/articles/360020685720-Usage-count-and-billing-in-DeepL-API): character-metered, not token-metered; no new regional quote inferred. |
| deepseek | [Native models and pricing](https://api-docs.deepseek.com/quick_start/pricing/); no change to native peak/off-peak or standalone Search/Fetch tariffs. |
| doubao | [Ark releases](https://console.volcengine.com/ark/region%3Acn-beijing/docs/model-release-announcement) and [pay-as-you-go](https://docs.volcengine.com/docs/ark/model-pricing?lang=zh&redirect=1). Release names and agent-plan discounts do not establish exact online billing for new DeepSeek snapshots. Preserve the existing exclusions. |
| fireworks | [Serverless pricing](https://docs.fireworks.ai/serverless/pricing) and [model directory](https://fireworks.ai/models); no new independently confirmed flat SKU change applied; keep separate priority, batch and media charging. |
| gemini | [API changelog](https://aistudio.google.com/docs/changelog), [deprecations](https://aistudio.google.com/docs/deprecations) and [pricing](https://aistudio.google.com/docs/pricing). Carbon/Argon December standard prices already scheduled. Gemini 4 Live and Live Translate need separate setup and billing qualification; legacy 2.5 redirects retain their previous safer operational guidance below. |
| geminiOpenaiCompatible | Shares the Developer catalog. Do not advertise Live contracts on the OpenAI-compatible text route. |
| groq | [Published models and prices](https://console.groq.com/docs/models); enterprise-only Muse Spark Open does not have a public tariff. |
| internal | Shared helper package: no upstream catalog. |
| jina | [Public model API](https://api.jina.ai/v1/models) and [pricing](https://jina.ai/api-dashboard/pricing/); preserve existing supported embedding, rerank and OCR endpoints rather than invent request support from the catalog. |
| lingyiwanwu | [Yi legacy platform notice](https://platform.lingyiwanwu.com/assets/) describes the service transition; no replacement endpoint or tariff inferred. |
| minimax | [Models](https://platform.minimax.cn/docs/guides/models-intro) and [prices](https://platform.minimax.cn/docs/pricing/overview); preserve native M3/M3.1 brackets and separate media pricing. |
| mistral | [Mistral pricing](https://docs.mistral.ai/inference/pricing) and [models](https://docs.mistral.ai/models); no new compatible flat rate confirmed. |
| moonshot | [Kimi API platform](https://platform.kimi.com/); distinguish CNY native K3.1 and Highspeed rates from resellers and separate cache-write prices. |
| muapi | [Model directory](https://muapi.ai/docs/models) and [pricing](https://muapi.ai/docs/pricing); retain dynamic model-specific video quotes and receipts. |
| novita | [Public API](https://api.novita.ai/v3/openai/models); update Hy4 Flash and Qwen MT Plus; Qwen3 VL Plus still lacks a complete final context-tier quote. |
| nvidia | [Hosted NIM catalog](https://build.nvidia.com/models); hosted access does not establish a public paid token tariff for each specialized model. |
| ollama | [Installed tags API](https://docs.ollama.com/api/tags); tags and quantization depend on the operator, not a provider's token rate. |
| openai | [Changelog](https://developers.openai.com/api/docs/changelog), [Chat Latest card](https://developers.openai.com/api/docs/models/chat-latest), [pricing](https://developers.openai.com/api/docs/pricing). Existing GPT-6.2 Standard and GPT-5.6 Sol schedule retained. Specialized Healthcare configs and Live 1.1 remain out of scope of the ordinary chat tariff. |
| openai_compatible | Shared normalization code; no independent upstream catalog. |
| openrouter | [Public models API](https://openrouter.ai/api/v1/models); update typed compatible models and flat prices; preserve separately-metered/conditional rates. |
| palm | [Former PaLM docs](https://ai.google.dev/palm_docs) no longer expose a current tariff; legacy alias retained. |
| proxy | Operator-defined upstream; no public canonical price or catalog. |
| replicate | [Platform prices](https://replicate.com/pricing) and [Gemini 3.1 Pro card](https://replicate.com/google/gemini-3.1-pro); retain independently priced existing tiers. |
| siliconflow | [Release notes](https://docs.siliconflow.cn/docs/release-notes/overview) and [model directory](https://cloud.siliconflow.cn/models). Annotate Xing4.0-29B December 4 and Hy4-preview December 7 retirements; no automatic model re-routing. |
| stepfun | [Step 5 GA](https://platform.stepfun.com/docs/zh/guides/models/step-5) and [pricing](https://platform.stepfun.com/docs/zh/guides/pricing/details); add GA, preserve preview grandfathering, do not add November 23 audio billing without protocol meters. |
| tencent | [Legacy Hunyuan pricing](https://cloud.tencent.com/document/product/1729/97731) and [TokenHub migration](https://cloud.tencent.com/document/product/1823/131382); legacy TC3 service is not TokenHub's API. |
| togetherai | [Together model and pricing docs](https://docs.together.ai/docs/serverless-models) and [public pricing](https://www.together.ai/pricing); no newly qualified flat contract in this pass; preserve hosted Qwen4/Hy4 and do not use dedicated pricing. |
| typesafe | [Jev model docs](https://docs.typesafe.ai/models); retain current versioned discovery and independently documented tariffs. |
| vertexai | [Cloud pricing](https://cloud.google.com/model-garden/pricing) and [model versions](https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/model-versions). Do not apply Developer API lifecycle, free-tier rates or token charging to Cloud regional deployments. |
| xai | [Grok pricing](https://docs.grok.com/developers/pricing) and [release notes](https://docs.grok.com/developers/release-notes); retain Grok 4.7 thresholds and keep restricted Fast/Voice paths separate. |
| xunfei | [Legacy Spark WebSocket](https://www.xfyun.cn/doc/spark/Web.html) and [billing](https://www.xfyun.cn/doc/spark/BillingDescription.html); preserve the legacy IDs and explicit free Lite. |
| xunfeiv2 | [Legacy Spark HTTP](https://www.xfyun.cn/doc/spark/X1http.html) and [separate MaaS](https://maas.xfyun.cn/doc/); no implicit migration. |
| zai | [GLM-5.4](https://docs.z.ai/guides/llm/glm-5.4) and [USD tariff](https://docs.z.ai/guides/overview/pricing); do not inherit CNY or coding-plan quotas. |
| zhipu | [BigModel prices](https://docs.bigmodel.cn/cn/guide/start/pricing); add its CNY GLM-5.4 entry and keep other brackets intact. |

### Remaining boundaries

- Gemini Developer now maps 2.5 Pro and 2.5 Flash to 3.8 Flash and 3.5
  Flash-Lite respectively. Use those explicit replacement IDs for current
  billing and behavior. Legacy IDs remain configured and their historical
  pricing is clearly identified; do not blindly copy a shared rate because the
  replacements change request schema and metering and the same provider catalog
  is used by other code paths. This is a compatibility exception, not a claim
  that the legacy flat quote is the current upstream charge.
- A model's omission from a machine-readable list may reflect paging,
  entitlement, location or an old row rather than retirement. Historical
  and operator-configurable IDs remain present. Per-host usage receipts,
  model-specific tools and region-specific prices require their own evidence.
- Pricing feeds and mutable aliases may change between fetch and deployment.
  Commercial discounts and account entitlements were not verified by
  submitting authenticated or paid requests.

## Validation

Run `make test-quick`, the adaptor suite, the quota and pricing suites, and
the effective catalog tests. The focused regression exercises advertised IDs,
provider-specific tariff resolution and existing request conversion; the
compiled golden detects any unintended changes to advertised rows or prices.
No authenticated upstream inference or production changes were performed.

### Machine-readable source fingerprints

- `openrouter`: `f0a30d5520121d8f1901cd446bd28fe414c51dc1ff4468959466b8032a3f4fc0`
- `deepinfra`: `6e11132bf3e2ad9e7a766d68b0f3d0c5cc7538cfe47d23dbe0d76689d5aa02e8`
- `novita`: `fc635171e97d4f1867d4697761de854d9b247c9ff103df0a3c6bf4475869d3e2`
- `cerebras`: `212f0f8c5a2ec790216a9327d1b1c44ec9a3f8b5f8fbc26418f71cde1fce3395`
- `jina`: `fa2696577096496e0fb1cdab441b1407f2fcb9aab340eec7adb297a8e38c3839`
