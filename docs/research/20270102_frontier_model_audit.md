# Frontier provider model catalogue: 2027-01-02

Scope: publicly documented model identifiers, native endpoint compatibility, and provider-specific prices. Rates are USD, and public documentation is not evidence of credentials, account access, or a successful live inference. Existing aliases are preserved unless an authoritative replacement is established.

| Provider | Verified current state |
| --- | --- |
| DeepSeek | [Release notes](https://api-docs.deepseek.com/updates/) identify DeepSeek-V4.1-Flash-1214 behind the existing `deepseek-flash` endpoint. [Pricing](https://api-docs.deepseek.com/quick_start/pricing/) retains its current tariff; the 2027 mainland China public holiday windows are from the [official State Council notice](https://english.www.gov.cn/policies/latestreleases/202611/06/content_WS6aed74dcc6d00ca5f9a0e22e.html). |
| xAI | The existing Grok 4.7 catalogue now includes the documented `grok-4.7-latest` alias. [Grok Imagine Video 1.5 Lite](https://docs.grok.com/developers/models/grok-imagine-video-1.5-lite) supports text/image to video, 1–15 seconds, $0.02/s (480p), $0.03/s (720p), $0.14/s (1080p upscale), $0.01/image input. The [video documentation](https://docs.grok.com/developers/model-capabilities/video/generation) establishes the supported request shape. |
| OpenAI | [API changelog](https://developers.openai.com/api/docs/changelog): GPT-6.3 Astra and Live 1.2 are already represented by the existing native catalogue. No addition justified for the ordinary public catalogue. |
| Anthropic | [Release notes](https://platform.claude.com/docs/en/release-notes/overview): current Opus/Sonnet 5.6 are already represented across native and partner catalogues. |
| AWS | [Bedrock document history](https://docs.aws.amazon.com/bedrock/latest/userguide/bedrock-ug-doc-history.html) announces other models, but neither Ergo 1.0 nor closed GPT-6.3 Astra is qualified through the existing Converse registry. No unverified identifier or tariff added. |
| Azure | [Foundry Grok model documentation](https://learn.microsoft.com/en-us/azure/foundry/foundry-models/how-to/use-foundry-models-grok) lists further partner offerings. Host-specific numeric public pricing and the existing adaptor transport were not sufficiently qualified; native xAI/OpenAI tariffs must not be substituted. |
| Google | [Gemini Helium](https://aistudio.google.com/docs/models/gemini-helium), its [developer pricing](https://aistudio.google.com/docs/pricing#gemini-helium), and [Vertex pricing](https://cloud.google.com/model-garden/pricing) match the existing ordinary Helium catalogue. [Gemini Titanium SKUs](https://cloud.google.com/skus/sku-groups/gen-ai-gemini-titanium) exist, but no exact publicly documented callable model identity was verified; SKU names are not model IDs. |

## Deferred transport and billing qualification

- [Grok 5 beta](https://docs.grok.com/developers/grok-5-beta): supported through the existing native Responses adaptor, with model-specific global endpoint, actual 256K prompt-tier promotional rates, documented 576K combined context and 128K default output, and native reasoning effort. [Best practices](https://docs.grok.com/developers/model-capabilities/text/best-practices) document streaming, temperature and top_p controls. The model is selectable for operators with upstream beta entitlement; channel configuration and existing credentials are unchanged. No live inference or claim of account access. Chat fallback and official US regional dispatch are rejected rather than silently rerouted; list prices and beta rate limitation are recorded without an invented end date. Hosted tools and file attachments can ignore the explicit output cap; admission conservatively reserves a provider-context allowance for input and output rather than relying on that cap, with actual cumulative token/tool usage settled by the existing receipt path. A reservation is not a hard provider spending cap.
- [Nano Banana 3 developer API](https://aistudio.google.com/docs/models/gemini-nano-banana-3) and [Vertex documentation](https://docs.cloud.google.com/gemini/platform/models/gemini/nano-banana-3): the high-resolution and layered image output accounting is distinct from existing Nano Banana 2.1. Existing fixed-size billing and OpenAI-compatible route cannot be assumed to implement that accounting. Defer until exact receipt/tariff handling and supported route are qualified.

## Offline qualification

`go test ./relay/adaptor/deepseek -count=1` and `go test ./relay/adaptor/xai -count=1` exercise current aliases, holiday boundary windows, native Lite request restrictions and output price resolution. No paid inference or credential use.


## Entitlement-neutral registry review

Provider entitlement is an upstream account property, not a reason to omit a documented callable model from the gateway. The existing native catalog already includes restricted Anthropic Mythos (native and Bedrock), specialized OpenAI variants, and restricted Gemini/Vertex model metadata. The Grok 5 Beta omission is corrected above. Remaining deferred entries in this review are distinguished by missing exact callable IDs, unqualified host-specific prices/receipts, or unsupported transport, rather than the operator's account entitlement. New model metadata does not edit existing channel membership or grant upstream access.
